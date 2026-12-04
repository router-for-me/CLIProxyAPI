package auth

import (
	"context"
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

// RoundRobinSelector provides a simple provider scoped round-robin selection strategy.
//
// Rotation continues from the identity of the previous pick rather than from a numeric
// index. Candidate slices shrink whenever a retry excludes already tried credentials or a
// credential enters cooldown, and indexing a monotonic counter into a shrinking slice
// silently re-seats the rotation, which starves some credentials and hammers others.
type RoundRobinSelector struct {
	mu         sync.Mutex
	lastPicked map[string]string
	maxKeys    int
}

// WeightedRoundRobinSelector provides smooth weighted round-robin selection.
type WeightedRoundRobinSelector struct {
	mu         sync.Mutex
	states     map[[32]byte]*weightedPoolState
	stateCount int
	maxKeys    int
	// largeStates holds one shared dynamic accumulator per (route, priority, transport)
	// bucket once a pool exceeds maxExactWeightedPoolMembers, preserving rotation credits
	// across transient retry exclusions and cooldowns.
	largeStates map[string]*weightedPoolState
	largeOrder  []string
}

// UnwrapWeightedRoundRobinSelector extracts the underlying *WeightedRoundRobinSelector
// from a bare selector or a SessionAffinitySelector wrapper.
func UnwrapWeightedRoundRobinSelector(selector Selector) *WeightedRoundRobinSelector {
	if weighted, ok := selector.(*WeightedRoundRobinSelector); ok {
		return weighted
	}
	if affinity, ok := selector.(*SessionAffinitySelector); ok && affinity != nil {
		if weighted, okFallback := affinity.fallback.(*WeightedRoundRobinSelector); okFallback {
			return weighted
		}
	}
	return nil
}

type smoothWeightedState struct {
	current map[string]int64
	weights map[string]int64
	peak    int
}

type weightedSelectorStateModelKey struct{}

func withWeightedSelectorStateModel(ctx context.Context, selector Selector, routeModel string) context.Context {
	if _, ok := selector.(*WeightedRoundRobinSelector); !ok || strings.TrimSpace(routeModel) == "" {
		return ctx
	}
	return context.WithValue(ctx, weightedSelectorStateModelKey{}, routeModel)
}

func weightedSelectorStateModel(ctx context.Context, availabilityModel string) string {
	if ctx != nil {
		if routeModel, ok := ctx.Value(weightedSelectorStateModelKey{}).(string); ok && strings.TrimSpace(routeModel) != "" {
			return routeModel
		}
	}
	return availabilityModel
}

// FillFirstSelector selects the first available credential (deterministic ordering).
// This "burns" one account before moving to the next, which can help stagger
// rolling-window subscription caps (e.g. chat message limits).
type FillFirstSelector struct{}

type blockReason int

const (
	blockReasonNone blockReason = iota
	blockReasonCooldown
	blockReasonDisabled
	blockReasonOther
)

type modelCooldownError struct {
	model          string
	resetIn        time.Duration
	provider       string
	cause          error
	claudeCooldown bool
	claudeSignals  map[string]string
}

// NewModelCooldownError creates an error representing model-level cooldown.
func NewModelCooldownError(model, provider string, resetIn time.Duration) error {
	return newModelCooldownErrorWithCause(model, provider, resetIn, nil)
}

func newModelCooldownError(model, provider string, resetIn time.Duration) *modelCooldownError {
	return newModelCooldownErrorWithCause(model, provider, resetIn, nil)
}

func newModelCooldownErrorWithCause(model, provider string, resetIn time.Duration, cause error) *modelCooldownError {
	return newModelCooldownErrorForCandidates(model, provider, resetIn, cause, isClaudeCooldownProvider(provider), nil)
}

func newModelCooldownErrorForCandidates(model, provider string, resetIn time.Duration, cause error, claudeCooldown bool, claudeSignals map[string]string) *modelCooldownError {
	if resetIn < 0 {
		resetIn = 0
	}
	return &modelCooldownError{
		model:          model,
		provider:       provider,
		resetIn:        resetIn,
		cause:          cause,
		claudeCooldown: claudeCooldown,
		claudeSignals:  maps.Clone(claudeSignals),
	}
}

func isClaudeCooldownProvider(provider string) bool {
	return strings.EqualFold(strings.TrimSpace(provider), "claude")
}

func (e *modelCooldownError) IsModelCooldown() bool {
	return true
}

func (e *modelCooldownError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *modelCooldownError) Error() string {
	modelName := e.model
	if modelName == "" {
		modelName = "requested model"
	}
	message := fmt.Sprintf("All credentials for model %s are cooling down", modelName)
	if e.provider != "" {
		message = fmt.Sprintf("%s via provider %s", message, e.provider)
	}
	resetSeconds := int(math.Ceil(e.resetIn.Seconds()))
	if resetSeconds < 0 {
		resetSeconds = 0
	}
	displayDuration := e.resetIn
	if displayDuration > 0 && displayDuration < time.Second {
		displayDuration = time.Second
	} else {
		displayDuration = displayDuration.Round(time.Second)
	}
	errorBody := map[string]any{
		"code":          "model_cooldown",
		"message":       message,
		"model":         e.model,
		"reset_time":    displayDuration.String(),
		"reset_seconds": resetSeconds,
	}
	if e.provider != "" {
		errorBody["provider"] = e.provider
	}
	if e.cause != nil {
		if causeText := ExtractUpstreamErrorSummary(e.cause.Error()); causeText != "" {
			errorBody["last_upstream_error"] = causeText
			message += fmt.Sprintf(" (last error: %s)", causeText)
			errorBody["message"] = message
		}
	}
	payload := map[string]any{"error": errorBody}
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Sprintf(`{"error":{"code":"model_cooldown","message":"%s"}}`, message)
	}
	return string(data)
}

var (
	sanitizerSchemeAuthPattern             = regexp.MustCompile(`(?i)((?:[A-Za-z0-9.+_\-]+:)?//)(?:[^:\s/@]+:[^@\s]+|[^@\s/]+)@`)
	sanitizerQueryParamPattern             = regexp.MustCompile(`(?i)([?&][A-Za-z0-9_.-]*(?:key|token|secret|password|auth|sig|signature)=)[^&\s,\r\n;]+`)
	sanitizerCookiePattern                 = regexp.MustCompile(`(?i)\b(?:set-)?cookie\s*:[^\r\n]+`)
	sanitizerAuthHeaderPattern             = regexp.MustCompile(`(?i)\bauthorization\s*[:=]\s*[^\r\n]+`)
	sanitizerNaturalSecretPattern          = regexp.MustCompile(`(?i)\b([A-Za-z0-9_.-]*(?:api[ _-]?key|access[ _-]?token|client[ _-]?secret|private[ _-]?key|secret[ _-]?key|password|secret|token|credentials?|sessionid))\s*(?:(?:is|was|provided|used)?\s*[:= ]\s*|\s+is\s+|\s+was\s+|\s+provided\s+|\s+)(?:"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|(?:[^\r\n;,|]+?(?:\s+(?:and|with|for|via)\s+|[,;|]|\r|\n|$)|[^\r\n;,|]+))`)
	sanitizerKVPattern                     = regexp.MustCompile(`(?i)((?:'|")?(?:[A-Za-z0-9_.-]*(?:key|token|secret|password|credential|credentials|bearer|sessionid|auth|signature|sig))(?:'|")?\s*[=:]\s*)(?:"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|(?:[^\r\n;,|]+?(?:\s+(?:and|with|for|via)\s+|[,;|]|\r|\n|$)|[^\r\n;,|]+))`)
	sanitizerInvalidTokenPattern           = regexp.MustCompile(`(?i)\b(invalid|bad|expired|unknown)\s+(?:api\s+key|access\s+token|refresh\s+token|token|key|secret|password|credentials?|bearer)\s*(?:[:= ]\s*)?(?:"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|[^\s,\r\n;]+)`)
	sanitizerSKKeyPattern                  = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9._~+/=-]{6,}|ghp_[A-Za-z0-9._~+/=-]{6,})\b`)
	sanitizerBearerPattern                 = regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	sanitizerDoubleQuotedPathPattern       = regexp.MustCompile(`"/[^"\r\n]+"`)
	sanitizerSingleQuotedPathPattern       = regexp.MustCompile(`'/[^'\r\n]+'`)
	sanitizerBacktickQuotedPathPattern     = regexp.MustCompile("`/[^`\r\n]+`")
	sanitizerPathConnectorPattern          = regexp.MustCompile(`(?i)\s+(to|from|into|onto|for|via|with|and)\s+/`)
	sanitizerUnixPathBeforeColonPattern    = regexp.MustCompile(`(^|[\s\(\[\{<"';,=])(/(?:[^/\s\r\n"',;?#()<>{}\[\]]+(?:\s+[^/\s\r\n"',;?#()<>{}\[\]]+)*/)*[^/:\s\r\n"',;?#()<>{}\[\]]+(?:\s+[^/:\s\r\n"',;?#()<>{}\[\]]+)*):\s+[A-Za-z0-9]`)
	sanitizerUnixPathBeforeNextPathPattern = regexp.MustCompile(`(^|[\s\(\[\{<"';,=])(/(?:[^/\s\r\n"',;?#()<>{}\[\]]+(?:\s+[^/\s\r\n"',;?#()<>{}\[\]]+)*/)*[^/:\s\r\n"',;?#()<>{}\[\]]+(?::[^/\s\r\n"',;?#()<>{}\[\]]+|\s+[^/:\s\r\n"',;?#()<>{}\[\]]+)*)(\s+/)`)
	sanitizerUnixPathStandardPattern       = regexp.MustCompile(`(^|[\s\(\[\{<"';,=])(/(?:[^/\s\r\n"',;?#()<>{}\[\]]+(?:\s+[^/\s\r\n"',;?#()<>{}\[\]]+)*/)*[^/:\s\r\n"',;?#()<>{}\[\]]+(?::[^/:\s\r\n"',;?#()<>{}\[\]]+)?)`)
	sanitizerFileExtPathPattern            = regexp.MustCompile(`(^|[\s"'` + "`" + `(\[,;=])(/[^\s:\r\n"'` + "`" + `,;\])>]+(?:\s+[^\s:\r\n"'` + "`" + `,;\])>]+)*\.(?:json|yaml|yml|key|pem|txt|log|toml|conf|env|crt|cer))`)
	sanitizerWindowsPathPattern            = regexp.MustCompile(`(?i)\b[A-Za-z]:\\[^\r\n:,;'"<>]+`)
	sanitizerWindowsUNCPathPattern         = regexp.MustCompile(`\\\\[^\r\n:,;'"<>]+\\[^\r\n:,;'"<>]+`)
)

// ExtractUpstreamErrorSummary extracts and sanitizes a concise error summary from upstream error strings.
func ExtractUpstreamErrorSummary(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	jsonPart := raw
	if idx := strings.Index(raw, ": {"); idx != -1 && idx < 50 {
		jsonPart = strings.TrimSpace(raw[idx+2:])
	}
	if ojson.Valid(jsonPart) {
		parsed := ojson.Parse(jsonPart)
		var code, message string
		if errNode := parsed.Get("error"); errNode.Exists() {
			if errNode.IsObject() {
				code = strings.TrimSpace(errNode.Get("code").String())
				if code == "" {
					code = strings.TrimSpace(errNode.Get("type").String())
				}
				message = strings.TrimSpace(errNode.Get("message").String())
			} else if errNode.Type == ojson.String {
				message = strings.TrimSpace(errNode.String())
			}
		}
		if code == "" && message == "" {
			code = strings.TrimSpace(parsed.Get("code").String())
			if code == "" {
				code = strings.TrimSpace(parsed.Get("type").String())
			}
			message = strings.TrimSpace(parsed.Get("message").String())
		}
		var summary string
		if code != "" && message != "" {
			if strings.EqualFold(code, message) || strings.Contains(strings.ToLower(message), strings.ToLower(code)) {
				summary = message
			} else {
				summary = code + ": " + message
			}
		} else if message != "" {
			summary = message
		} else if code != "" {
			summary = code
		}
		if summary != "" {
			return SanitizeUpstreamErrorSummary(summary)
		}
	}
	return SanitizeUpstreamErrorSummary(raw)
}

func sanitizeUpstreamErrorSummaryNoTruncate(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = sanitizerSchemeAuthPattern.ReplaceAllString(s, "${1}[REDACTED_AUTH]@")
	s = sanitizerQueryParamPattern.ReplaceAllString(s, "${1}[REDACTED]")
	s = sanitizerDoubleQuotedPathPattern.ReplaceAllString(s, `"[REDACTED_PATH]"`)
	s = sanitizerSingleQuotedPathPattern.ReplaceAllString(s, `'[REDACTED_PATH]'`)
	s = sanitizerBacktickQuotedPathPattern.ReplaceAllString(s, "`[REDACTED_PATH]`")
	s = sanitizerWindowsPathPattern.ReplaceAllString(s, "[REDACTED_PATH]")
	s = sanitizerWindowsUNCPathPattern.ReplaceAllString(s, "[REDACTED_PATH]")

	// Handle connector-separated paths like "copy /tmp/a TO /tmp/b: denied"
	if loc := sanitizerPathConnectorPattern.FindStringSubmatchIndex(s); loc != nil {
		firstPart := s[:loc[0]]
		connRaw := s[loc[0] : loc[1]-1]
		secondPart := "/" + s[loc[1]:]
		return sanitizeUpstreamErrorSummaryNoTruncate(firstPart) + connRaw + sanitizeUpstreamErrorSummaryNoTruncate(secondPart)
	}

	// Handle path before colon error delimiter, finding the first known error or first colon
	var colonIdx = -1
	knownErrorPrefixes := []string{
		"permission denied", "no such file", "file not found", "access denied",
		"operation not permitted", "denied", "read-only", "is a directory",
		"not a directory", "cannot find", "no space", "connection refused",
		"timeout", "failed", "error", "not supported", "invalid argument",
	}
	for _, errWord := range knownErrorPrefixes {
		target := ": " + errWord
		if idx := strings.Index(strings.ToLower(s), target); idx != -1 {
			if colonIdx == -1 || idx < colonIdx {
				colonIdx = idx
			}
		}
	}
	if colonIdx == -1 {
		colonIdx = strings.Index(s, ": ")
	}

	if colonIdx != -1 {
		prefix := s[:colonIdx]
		suffix := s[colonIdx:]
		slashIdx := -1
		for i := 0; i < len(prefix); i++ {
			if prefix[i] == '/' {
				if i > 0 && prefix[i-1] == '/' {
					continue
				}
				if i >= 6 && (strings.HasSuffix(prefix[:i], "http:/") || strings.HasSuffix(prefix[:i], "https:/") || strings.HasSuffix(prefix[:i], "://")) {
					continue
				}
				if i == 0 || prefix[i-1] == ' ' || prefix[i-1] == '\t' || prefix[i-1] == '(' || prefix[i-1] == '[' || prefix[i-1] == '{' || prefix[i-1] == '<' || prefix[i-1] == '"' || prefix[i-1] == '\'' || prefix[i-1] == '`' || prefix[i-1] == '=' {
					slashIdx = i
					break
				}
			}
		}
		if slashIdx != -1 {
			lead := prefix[:slashIdx]
			pathPart := prefix[slashIdx:]
			trailPunct := ""
			for len(pathPart) > 0 && (pathPart[len(pathPart)-1] == ')' || pathPart[len(pathPart)-1] == ']' || pathPart[len(pathPart)-1] == '}' || pathPart[len(pathPart)-1] == '>') {
				trailPunct = string(pathPart[len(pathPart)-1]) + trailPunct
				pathPart = pathPart[:len(pathPart)-1]
			}
			if strings.Contains(pathPart, " /") {
				segments := strings.Split(pathPart, " /")
				for j := range segments {
					segments[j] = "[REDACTED_PATH]"
				}
				pathPart = strings.Join(segments, " ")
			} else {
				pathPart = "[REDACTED_PATH]"
			}
			s = lead + pathPart + trailPunct + suffix
		}
	}

	for i := 0; i < 3; i++ {
		prev := s
		s = sanitizerUnixPathStandardPattern.ReplaceAllString(s, "${1}[REDACTED_PATH]")
		if s == prev {
			break
		}
	}
	s = sanitizerFileExtPathPattern.ReplaceAllString(s, "${1}[REDACTED_PATH]")
	s = sanitizerCookiePattern.ReplaceAllString(s, "Cookie: [REDACTED]")
	s = sanitizerAuthHeaderPattern.ReplaceAllString(s, "Authorization: [REDACTED]")
	s = sanitizerSKKeyPattern.ReplaceAllString(s, "sk-[REDACTED]")
	s = sanitizerBearerPattern.ReplaceAllString(s, "Bearer [REDACTED]")
	s = sanitizerInvalidTokenPattern.ReplaceAllString(s, `${1} token [REDACTED]`)
	s = sanitizerNaturalSecretPattern.ReplaceAllString(s, `${1}: [REDACTED]`)
	s = sanitizerKVPattern.ReplaceAllString(s, `${1}[REDACTED]`)
	return s
}

// SanitizeUpstreamErrorSummary removes sensitive credentials, tokens, and paths, and bounds length.
func SanitizeUpstreamErrorSummary(s string) string {
	s = sanitizeUpstreamErrorSummaryNoTruncate(s)
	runes := []rune(s)
	if len(runes) > 256 {
		if len(runes) > 253 {
			return string(runes[:253]) + "..."
		}
		return string(runes) + "..."
	}
	return s
}

func (e *modelCooldownError) StatusCode() int {
	return http.StatusTooManyRequests
}

func (e *modelCooldownError) resetSeconds() int64 {
	if e == nil || e.resetIn <= 0 {
		return 0
	}
	seconds := int64(e.resetIn / time.Second)
	if e.resetIn%time.Second > 0 {
		seconds++
	}
	return seconds
}

// SafeResponseHeaders exposes only the locally trusted cooldown headers.
func (e *modelCooldownError) SafeResponseHeaders() http.Header {
	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	headers.Set("Retry-After", strconv.FormatInt(e.resetSeconds(), 10))
	return headers
}

func (e *modelCooldownError) Headers() http.Header {
	headers := e.SafeResponseHeaders()
	if e != nil && e.claudeCooldown && e.resetIn > 0 {
		e.appendClaudeUnifiedHeaders(headers)
	}
	return headers
}

func (e *modelCooldownError) appendClaudeUnifiedHeaders(headers http.Header) {
	resetSeconds := e.resetSeconds()
	if resetSeconds <= 0 {
		return
	}
	resetAt := time.Now().Unix() + resetSeconds
	resetStr := strconv.FormatInt(resetAt, 10)

	if hasRejectedClaudeUnifiedSignals(e.claudeSignals) {
		for key, value := range e.claudeSignals {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(key)), "anthropic-ratelimit-unified-") {
				headers.Set(key, value)
			}
		}
		headers.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		headers.Set("Anthropic-Ratelimit-Unified-Reset", resetStr)

		rejWindows := rejectedClaudeUnifiedWindows(headers)
		claim := strings.ToLower(strings.TrimSpace(headers.Get("Anthropic-Ratelimit-Unified-Representative-Claim")))
		if len(rejWindows) == 0 && claim == "" && isClaudeOverageOnlyHeaders(headers) {
			claim = "overage"
			headers.Set("Anthropic-Ratelimit-Unified-Representative-Claim", claim)
		}
		if len(rejWindows) == 0 && claim != "overage" {
			fallbackWindow := fallbackClaudeWindowForClaim(headers, claim, e.resetIn)
			if fallbackWindow != "" {
				statusHeader := claudeUnifiedWindowHeader(fallbackWindow, "Status")
				if strings.TrimSpace(headers.Get(statusHeader)) == "" {
					headers.Set(statusHeader, "rejected")
					rejWindows = append(rejWindows, fallbackWindow)
				}
			}
		}

		if len(rejWindows) == 1 {
			headers.Set(claudeUnifiedWindowHeader(rejWindows[0], "Reset"), resetStr)
		} else if len(rejWindows) > 1 {
			latestHeader := ""
			var latestEpoch int64
			for _, window := range rejWindows {
				resetHeader := claudeUnifiedWindowHeader(window, "Reset")
				raw := strings.TrimSpace(headers.Get(resetHeader))
				if raw == "" {
					headers.Set(resetHeader, resetStr)
					continue
				}
				if parsed, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil && (latestHeader == "" || parsed >= latestEpoch) {
					latestHeader = resetHeader
					latestEpoch = parsed
				}
			}
			if latestHeader != "" {
				headers.Set(latestHeader, resetStr)
			}
		}

		if claim == "" {
			if inferred := inferClaudeRepresentativeClaim(headers, rejWindows, e.resetIn); inferred != "" {
				headers.Set("Anthropic-Ratelimit-Unified-Representative-Claim", inferred)
			}
		}
		if strings.TrimSpace(headers.Get("Anthropic-Ratelimit-Unified-Overage-Status")) == "" {
			headers.Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
		}
		return
	}

	claim := "five_hour"
	if e.resetIn > 5*time.Hour {
		claim = "seven_day"
	}
	headers.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
	headers.Set("Anthropic-Ratelimit-Unified-Reset", resetStr)
	headers.Set("Anthropic-Ratelimit-Unified-Representative-Claim", claim)
	headers.Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
	if claim == "five_hour" {
		headers.Set("Anthropic-Ratelimit-Unified-5h-Status", "rejected")
		headers.Set("Anthropic-Ratelimit-Unified-5h-Reset", resetStr)
	} else {
		headers.Set("Anthropic-Ratelimit-Unified-7d-Status", "rejected")
		headers.Set("Anthropic-Ratelimit-Unified-7d-Reset", resetStr)
	}
}

func claudeUnifiedWindowName(headerKey string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(headerKey))
	rest, hasPrefix := strings.CutPrefix(lower, "anthropic-ratelimit-unified-")
	if !hasPrefix {
		return "", false
	}
	window, hasSuffix := strings.CutSuffix(rest, "-status")
	if !hasSuffix || window == "" || window == "overage" {
		return "", false
	}
	return window, true
}

func claudeUnifiedWindowHeader(window, field string) string {
	return http.CanonicalHeaderKey("Anthropic-Ratelimit-Unified-" + window + "-" + field)
}

func rejectedClaudeUnifiedWindows(headers http.Header) []string {
	var windows []string
	for key := range headers {
		window, ok := claudeUnifiedWindowName(key)
		if ok && strings.EqualFold(strings.TrimSpace(headers.Get(key)), "rejected") {
			windows = append(windows, window)
		}
	}
	sort.Strings(windows)
	return windows
}

func isAllowedClaudeWindowStatus(status string) bool {
	lower := strings.ToLower(strings.TrimSpace(status))
	return lower == "allowed" || lower == "allowed_warning"
}

func isClaudeUtilizationBelowCap(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	u, errParse := strconv.ParseFloat(raw, 64)
	if errParse != nil || math.IsNaN(u) || math.IsInf(u, 0) {
		return false
	}
	return u >= 0 && u < 1.0
}

func isClaudeOverageOnlyHeaders(headers http.Header) bool {
	overageRejected := strings.EqualFold(strings.TrimSpace(headers.Get("Anthropic-Ratelimit-Unified-Overage-Status")), "rejected") ||
		strings.TrimSpace(headers.Get("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason")) != ""
	if !overageRejected {
		return false
	}
	status5h := strings.TrimSpace(headers.Get("Anthropic-Ratelimit-Unified-5h-Status"))
	status7d := strings.TrimSpace(headers.Get("Anthropic-Ratelimit-Unified-7d-Status"))
	allowed5h := isAllowedClaudeWindowStatus(status5h)
	allowed7d := isAllowedClaudeWindowStatus(status7d)
	if allowed5h && allowed7d {
		return true
	}
	if allowed7d && status5h == "" {
		util5h := strings.TrimSpace(headers.Get("Anthropic-Ratelimit-Unified-5h-Utilization"))
		if util5h == "" || isClaudeUtilizationBelowCap(util5h) {
			return true
		}
	}
	if allowed5h && status7d == "" && isClaudeUtilizationBelowCap(headers.Get("Anthropic-Ratelimit-Unified-7d-Utilization")) {
		return true
	}
	return false
}

func fallbackClaudeWindowForClaim(headers http.Header, claim string, resetIn time.Duration) string {
	switch {
	case claim == "seven_day_overage_included":
		return "7d_oi"
	case strings.HasPrefix(claim, "seven_day_"):
		if suffix := strings.TrimPrefix(claim, "seven_day_"); suffix != "" {
			return "7d_" + suffix
		}
	case claim == "seven_day":
		return "7d"
	case claim == "five_hour":
		return "5h"
	case claim == "":
		allowed5h := isAllowedClaudeWindowStatus(headers.Get("Anthropic-Ratelimit-Unified-5h-Status"))
		allowed7d := isAllowedClaudeWindowStatus(headers.Get("Anthropic-Ratelimit-Unified-7d-Status"))
		switch {
		case allowed5h && allowed7d:
			return ""
		case allowed5h:
			return "7d"
		case allowed7d:
			return "5h"
		case resetIn > 5*time.Hour:
			return "7d"
		default:
			return "5h"
		}
	}
	return ""
}

func inferClaudeRepresentativeClaim(headers http.Header, windows []string, resetIn time.Duration) string {
	has5h := false
	has7d := false
	has7dOI := false
	modelFamily7d := ""
	otherWindow := ""
	for _, window := range windows {
		switch {
		case window == "7d_oi":
			has7dOI = true
		case strings.HasPrefix(window, "7d_"):
			if modelFamily7d == "" {
				modelFamily7d = "seven_day_" + strings.TrimPrefix(window, "7d_")
			}
		case window == "7d":
			has7d = true
		case window == "5h":
			has5h = true
		default:
			if otherWindow == "" {
				otherWindow = window
			}
		}
	}
	switch {
	case has7dOI:
		return "seven_day_overage_included"
	case modelFamily7d != "":
		return modelFamily7d
	case has7d:
		return "seven_day"
	case has5h:
		return "five_hour"
	case otherWindow != "":
		return otherWindow
	}
	if strings.EqualFold(strings.TrimSpace(headers.Get("Anthropic-Ratelimit-Unified-Overage-Status")), "rejected") ||
		strings.TrimSpace(headers.Get("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason")) != "" {
		return "overage"
	}
	allowed5h := isAllowedClaudeWindowStatus(headers.Get("Anthropic-Ratelimit-Unified-5h-Status"))
	allowed7d := isAllowedClaudeWindowStatus(headers.Get("Anthropic-Ratelimit-Unified-7d-Status"))
	switch {
	case allowed5h && allowed7d:
		return ""
	case allowed5h:
		return "seven_day"
	case allowed7d:
		return "five_hour"
	case resetIn > 5*time.Hour:
		return "seven_day"
	default:
		return "five_hour"
	}
}

func hasRejectedClaudeUnifiedSignals(signals map[string]string) bool {
	if len(signals) == 0 {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(signals["Anthropic-Ratelimit-Unified-Status"]), "rejected") {
		return true
	}
	for key, val := range signals {
		if _, ok := claudeUnifiedWindowName(key); ok && strings.EqualFold(strings.TrimSpace(val), "rejected") {
			return true
		}
	}
	return false
}

func claudeSignalsFromEvaluatedQuota(q QuotaState) (bool, map[string]string) {
	if hasRejectedClaudeUnifiedSignals(q.cooldownSignals) {
		return true, maps.Clone(q.cooldownSignals)
	}
	if q.cooldownEvaluated {
		return false, nil
	}
	if hasRejectedClaudeUnifiedSignals(q.Signals) {
		return true, maps.Clone(q.Signals)
	}
	return false, nil
}

func claudeUnifiedCooldownForAuth(auth *Auth, model string, now time.Time) (bool, map[string]string) {
	if auth == nil || executorKeyFromAuth(auth) != "claude" {
		return false, nil
	}
	if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
		state := existingModelState(auth, model)
		if state != nil && state.NextRetryAfter.After(auth.Quota.NextRecoverAt) {
			if shadow := state.credentialQuotaShadow; shadow != nil {
				if !shadow.Quota.Exceeded || !shadow.Quota.NextRecoverAt.After(now) || shadow.NextRetryAfter.After(shadow.Quota.NextRecoverAt) {
					return false, nil
				}
				if strings.EqualFold(strings.TrimSpace(shadow.Quota.Reason), "cloudflare challenge") {
					return false, nil
				}
				return claudeSignalsFromEvaluatedQuota(shadow.Quota)
			}
			return false, nil
		}
		if ok, signals := claudeSignalsFromEvaluatedQuota(auth.Quota); ok {
			return true, signals
		}
		if state != nil && !state.Quota.NextRecoverAt.Before(auth.Quota.NextRecoverAt) {
			if ok, signals := claudeSignalsFromEvaluatedQuota(state.Quota); ok {
				return true, signals
			}
		}
		return true, nil
	}
	if len(auth.ModelStates) > 0 {
		if model == "" {
			if !auth.Unavailable {
				return false, nil
			}
			keys := make([]string, 0, len(auth.ModelStates))
			for key := range auth.ModelStates {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			var earliestRecover time.Time
			var earliestSignals map[string]string
			found := false
			for _, key := range keys {
				st := auth.ModelStates[key]
				if st != nil && (st.credentialQuotaPropagated || st.Quota.Reason == "credential_quota") {
					st = st.credentialQuotaShadow
				}
				if st == nil || !st.Quota.Exceeded || !st.Quota.NextRecoverAt.After(now) || st.NextRetryAfter.After(st.Quota.NextRecoverAt) {
					return false, nil
				}
				if strings.EqualFold(strings.TrimSpace(st.Quota.Reason), "cloudflare challenge") {
					return false, nil
				}
				okSt, sig := claudeSignalsFromEvaluatedQuota(st.Quota)
				if !okSt {
					return false, nil
				}
				if !found || st.Quota.NextRecoverAt.Before(earliestRecover) {
					found = true
					earliestRecover = st.Quota.NextRecoverAt
					earliestSignals = sig
				}
			}
			return found, earliestSignals
		}
		state := existingModelState(auth, model)
		if state != nil && (state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota") {
			state = state.credentialQuotaShadow
		}
		if state == nil || !state.Quota.Exceeded || !state.Quota.NextRecoverAt.After(now) || state.NextRetryAfter.After(state.Quota.NextRecoverAt) {
			return false, nil
		}
		if strings.EqualFold(strings.TrimSpace(state.Quota.Reason), "cloudflare challenge") {
			return false, nil
		}
		return claudeSignalsFromEvaluatedQuota(state.Quota)
	}
	if !auth.Quota.Exceeded || !auth.Quota.NextRecoverAt.After(now) || auth.NextRetryAfter.After(auth.Quota.NextRecoverAt) {
		return false, nil
	}
	if strings.EqualFold(strings.TrimSpace(auth.Quota.Reason), "cloudflare challenge") {
		return false, nil
	}
	return claudeSignalsFromEvaluatedQuota(auth.Quota)
}

func claudeCooldownMetadataForAuths(ctx context.Context, auths []*Auth, modelForAuth func(*Auth) string, now time.Time, clientHeaders ...http.Header) (bool, map[string]string) {
	if len(auths) == 0 {
		return false, nil
	}
	var earliestAuth *Auth
	var earliestSignals map[string]string
	var earliestNext time.Time
	for _, candidate := range auths {
		checkModel := ""
		if modelForAuth != nil {
			checkModel = modelForAuth(candidate)
		}
		okClaude, signals := claudeUnifiedCooldownForAuth(candidate, checkModel, now)
		if !okClaude {
			return false, nil
		}
		blocked, reason, next := isAuthBlockedForModelForRequest(ctx, candidate, checkModel, now, clientHeaders...)
		if blocked && reason == blockReasonCooldown && next.After(now) {
			if earliestAuth == nil || next.Before(earliestNext) || (next.Equal(earliestNext) && candidate.ID < earliestAuth.ID) {
				earliestAuth = candidate
				earliestSignals = signals
				earliestNext = next
			}
		}
	}
	if earliestAuth == nil {
		return false, nil
	}
	return true, earliestSignals
}

func authPriority(auth *Auth) int {
	if auth == nil {
		return 0
	}
	return CandidatePriority(auth.Attributes)
}

func authWeight(auth *Auth) int64 {
	weight, _ := auth.RoutingWeight()
	return weight
}

func canonicalModelKey(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	parsed := thinking.ParseSuffix(model)
	modelName := strings.TrimSpace(parsed.ModelName)
	if modelName == "" {
		return model
	}
	return modelName
}

func canonicalModelLookupKey(model string) string {
	return strings.ToLower(canonicalModelKey(model))
}

func sameCanonicalModelKey(left, right string) bool {
	leftKey := canonicalModelLookupKey(left)
	if leftKey == "" {
		return false
	}
	return leftKey == canonicalModelLookupKey(right)
}

// AuthWebsocketsEnabled applies the attribute override before the metadata fallback.
func AuthWebsocketsEnabled(auth *Auth) bool {
	enabled, _ := auth.BoolOption("websockets")
	return enabled
}

func preferCodexWebsocketAuths(ctx context.Context, provider string, available []*Auth) []*Auth {
	if len(available) == 0 {
		return available
	}
	if !cliproxyexecutor.DownstreamWebsocket(ctx) {
		return available
	}
	if !strings.EqualFold(strings.TrimSpace(provider), "codex") {
		return available
	}

	wsEnabled := make([]*Auth, 0, len(available))
	for i := 0; i < len(available); i++ {
		candidate := available[i]
		if AuthWebsocketsEnabled(candidate) {
			wsEnabled = append(wsEnabled, candidate)
		}
	}
	if len(wsEnabled) > 0 {
		return wsEnabled
	}
	return available
}

func collectAvailableByPriority(auths []*Auth, model string, now time.Time) (available map[int][]*Auth, cooldownCount int, earliest time.Time) {
	return collectAvailableByPriorityForRequest(nil, auths, model, now)
}

func collectAvailableByPriorityForRequest(ctx context.Context, auths []*Auth, model string, now time.Time, clientHeaders ...http.Header) (available map[int][]*Auth, cooldownCount int, earliest time.Time) {
	available = make(map[int][]*Auth)
	for i := 0; i < len(auths); i++ {
		candidate := auths[i]
		blocked, reason, next := isAuthBlockedForModelForRequest(ctx, candidate, model, now, clientHeaders...)
		if !blocked {
			priority := authPriority(candidate)
			available[priority] = append(available[priority], candidate)
			continue
		}
		if reason == blockReasonCooldown {
			cooldownCount++
		}
		if reason != blockReasonDisabled && next.After(now) && (earliest.IsZero() || next.Before(earliest)) {
			earliest = next
		}
	}
	return available, cooldownCount, earliest
}

func getAvailableAuths(auths []*Auth, provider, model string, now time.Time) ([]*Auth, error) {
	return getAvailableAuthsWithPriorityMode(auths, provider, model, now, false)
}

type prevalidatedAuthCandidatesKey struct{}

func getSelectorAvailableAuths(ctx context.Context, auths []*Auth, provider, model string, now time.Time) ([]*Auth, error) {
	return getSelectorAvailableAuthsWithPriorityMode(ctx, auths, provider, model, now, false)
}

func getSelectorAvailableAuthsAcrossPriorities(ctx context.Context, auths []*Auth, provider, model string, now time.Time) ([]*Auth, error) {
	return getSelectorAvailableAuthsWithPriorityMode(ctx, auths, provider, model, now, true)
}

func getSelectorAvailableAuthsWithPriorityMode(ctx context.Context, auths []*Auth, provider, model string, now time.Time, allPriorities bool) ([]*Auth, error) {
	if ctx != nil {
		if validated, _ := ctx.Value(prevalidatedAuthCandidatesKey{}).(bool); validated && len(auths) > 0 {
			// The manager already resolved each credential's upstream model and supplied
			// ID-sorted candidates. Rechecking the alias or an empty model would apply
			// unrelated cooldowns. Affinity bindings may span all priority tiers, but
			// fallback selection must still use the highest available tier.
			if !allPriorities {
				return highestPriorityAuths(auths), nil
			}
			return auths, nil
		}
	}
	return getAvailableAuthsWithPriorityModeForRequest(ctx, auths, provider, model, now, allPriorities)
}

func getAvailableAuthsAcrossPriorities(auths []*Auth, provider, model string, now time.Time) ([]*Auth, error) {
	return getAvailableAuthsWithPriorityMode(auths, provider, model, now, true)
}

func getAvailableAuthsWithPriorityMode(auths []*Auth, provider, model string, now time.Time, allPriorities bool) ([]*Auth, error) {
	return getAvailableAuthsWithPriorityModeForRequest(nil, auths, provider, model, now, allPriorities)
}

func getAvailableAuthsWithPriorityModeForRequest(ctx context.Context, auths []*Auth, provider, model string, now time.Time, allPriorities bool, clientHeaders ...http.Header) ([]*Auth, error) {
	if len(auths) == 0 {
		return nil, &Error{Code: "auth_not_found", Message: "no auth candidates"}
	}

	availableByPriority, cooldownCount, earliest := collectAvailableByPriorityForRequest(ctx, auths, model, now, clientHeaders...)
	if len(availableByPriority) == 0 {
		if cooldownCount == len(auths) && !earliest.IsZero() {
			providerForError := provider
			if providerForError == "mixed" {
				providerForError = ""
			}
			resetIn := earliest.Sub(now)
			if resetIn < 0 {
				resetIn = 0
			}
			claudeCooldown, claudeSignals := claudeCooldownMetadataForAuths(ctx, auths, func(*Auth) string {
				return model
			}, now, clientHeaders...)
			return nil, newModelCooldownErrorForCandidates(model, providerForError, resetIn, nil, claudeCooldown, claudeSignals)
		}
		var blockingReasons CredentialBlockingSummary
		for _, candidate := range auths {
			blocked, reason, _ := isAuthBlockedForModelForRequest(ctx, candidate, model, now, clientHeaders...)
			if blocked && reason != blockReasonDisabled {
				blockingReasons.RecordCandidate(ctx, candidate, model, now, clientHeaders...)
			}
		}
		return nil, newAuthUnavailableErrorWithCauseAndSummary(earliest, now, nil, blockingReasons.BlockingSummary())
	}

	return availableAuthsFromPriorityBuckets(availableByPriority, allPriorities), nil
}

// availableAuthsFromPriorityBuckets flattens availability buckets into a stable, ID-sorted slice.
// When allPriorities is false only the highest available priority tier is returned.
// When allPriorities is true every tier is merged, so the result carries no priority ordering:
// use it for membership checks or feed it to highestPriorityAuths, never as a priority-ordered
// selection order.
func availableAuthsFromPriorityBuckets(availableByPriority map[int][]*Auth, allPriorities bool) []*Auth {
	var candidates []*Auth
	if allPriorities {
		total := 0
		for _, bucket := range availableByPriority {
			total += len(bucket)
		}
		candidates = make([]*Auth, 0, total)
		for _, bucket := range availableByPriority {
			candidates = append(candidates, bucket...)
		}
	} else {
		bestPriority := 0
		found := false
		for priority := range availableByPriority {
			if !found || priority > bestPriority {
				bestPriority = priority
				found = true
			}
		}
		bucket := availableByPriority[bestPriority]
		candidates = make([]*Auth, 0, len(bucket))
		candidates = append(candidates, bucket...)
	}
	if len(candidates) > 1 {
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].ID < candidates[j].ID })
	}
	return candidates
}

// highestPriorityAuths narrows an availability slice to its highest priority tier while
// preserving the input order. The input slice is returned unchanged when every candidate
// already shares the highest priority, so the common single-tier case allocates nothing.
func highestPriorityAuths(auths []*Auth) []*Auth {
	if len(auths) <= 1 {
		return auths
	}
	bestPriority := 0
	bestCount := 0
	for _, auth := range auths {
		priority := authPriority(auth)
		switch {
		case bestCount == 0 || priority > bestPriority:
			bestPriority = priority
			bestCount = 1
		case priority == bestPriority:
			bestCount++
		}
	}
	if bestCount == len(auths) {
		return auths
	}
	highest := make([]*Auth, 0, bestCount)
	for _, auth := range auths {
		if authPriority(auth) == bestPriority {
			highest = append(highest, auth)
		}
	}
	return highest
}

// Pick selects the next available auth for the provider in a round-robin manner.
func (s *RoundRobinSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	if isAntigravityPromptCacheKeepalive(provider, auths, opts) {
		return nil, unboundKeepaliveError()
	}
	now := time.Now()
	available, err := getSelectorAvailableAuths(ctx, auths, provider, model, now)
	if err != nil {
		return nil, err
	}
	available = preferCodexWebsocketAuths(ctx, provider, available)
	key := provider + ":" + canonicalModelLookupKey(model)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastPicked == nil {
		s.lastPicked = make(map[string]string)
	}
	limit := s.maxKeys
	if limit <= 0 {
		limit = 4096
	}

	s.ensureRotationKey(key, limit)
	picked := available[successorIndex(available, s.lastPicked[key])]
	s.lastPicked[key] = picked.ID
	return picked, nil
}

// successorIndex returns the index of the first candidate ordered after lastID, wrapping to
// the start of the ring. Candidates arrive sorted by ID, so this resumes the rotation at the
// credential that follows the previous pick even when candidates were filtered out in
// between. An empty lastID starts at the head.
func successorIndex(available []*Auth, lastID string) int {
	return PickReadyIndex(len(available), lastID, func(i int) string { return available[i].ID }, nil)
}

// ensureRotationKey ensures the rotation map has capacity for the given key.
// Must be called with s.mu held.
func (s *RoundRobinSelector) ensureRotationKey(key string, limit int) {
	if _, ok := s.lastPicked[key]; !ok && len(s.lastPicked) >= limit {
		s.lastPicked = make(map[string]string)
	}
}

func positiveWeightAuths(auths []*Auth) []*Auth {
	weightedCandidates := make([]*Auth, 0, len(auths))
	for _, auth := range auths {
		if authWeight(auth) > 0 {
			weightedCandidates = append(weightedCandidates, auth)
		}
	}
	return weightedCandidates
}

// Pick selects the next available auth using smooth weighted round-robin.
func (s *WeightedRoundRobinSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	if isAntigravityPromptCacheKeepalive(provider, auths, opts) {
		return nil, unboundKeepaliveError()
	}
	picked, reservation, errPick := s.reserveForRequest(ctx, provider, model, opts, auths, nil)
	if errPick != nil {
		return nil, errPick
	}
	reservation.finish(true)
	return picked, nil
}

// maxSmoothWeightedStateEntries is the floor bound on a single accumulator map so
// permanently removed credentials cannot leak entries on small pools. Larger pools scale
// their prune bound with the historical peak size (2*peak) so transient retry exclusions
// and cooldowns never wipe accumulated credits.
const maxSmoothWeightedStateEntries = 1024

// prepare syncs the configured weights into the state without discarding accumulated
// credits. Credits are reset only when a credential's configured weight actually changes,
// never when the candidate set shrinks temporarily (retry exclusions, cooldowns, session
// affinity), because discarding credits there would collapse selection onto the first
// candidate in slice order.
func (s *smoothWeightedState) prepare(weights map[string]int64) {
	if len(weights) > s.peak {
		s.peak = len(weights)
	}
	if s.current == nil || weightsConfigChanged(s.weights, weights) {
		s.current = make(map[string]int64, len(weights))
	}
	if s.weights == nil {
		s.weights = make(map[string]int64, len(weights))
	}
	for authID, weight := range weights {
		s.weights[authID] = weight
	}
	s.pruneStale(weights)
}

func (s *smoothWeightedState) pruneLimit() int {
	if scaled := 2 * s.peak; scaled > maxSmoothWeightedStateEntries {
		return scaled
	}
	return maxSmoothWeightedStateEntries
}

// pruneStale drops entries for credentials outside the current candidate set, but only
// once a map exceeds the scaled safety bound, so transient exclusions keep their credits.
func (s *smoothWeightedState) pruneStale(weights map[string]int64) {
	limit := s.pruneLimit()
	if len(s.current) <= limit && len(s.weights) <= limit {
		return
	}
	for authID := range s.current {
		if _, ok := weights[authID]; !ok {
			delete(s.current, authID)
		}
	}
	for authID := range s.weights {
		if _, ok := weights[authID]; !ok {
			delete(s.weights, authID)
		}
	}
}

// weightsConfigChanged reports whether any credential present in both vectors has a
// different configured weight. Credentials that are merely missing from one side are
// ignored, since a candidate subset is not a configuration change.
func weightsConfigChanged(left, right map[string]int64) bool {
	if len(left) == 0 {
		return false
	}
	for authID, weight := range right {
		if previous, ok := left[authID]; ok && previous != weight {
			return true
		}
	}
	return false
}

func authWeightVector(auths []*Auth) map[string]int64 {
	weights := make(map[string]int64, len(auths))
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		if weight := authWeight(auth); weight > 0 {
			weights[auth.ID] = weight
		}
	}
	return weights
}

func saturatingAddInt64(value, delta int64) int64 {
	if delta > 0 && value > math.MaxInt64-delta {
		return math.MaxInt64
	}
	if delta < 0 && value < math.MinInt64-delta {
		return math.MinInt64
	}
	return value + delta
}

// Pick selects the first available auth for the provider in a deterministic manner.
func (s *FillFirstSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	if isAntigravityPromptCacheKeepalive(provider, auths, opts) {
		return nil, unboundKeepaliveError()
	}
	now := time.Now()
	available, err := getSelectorAvailableAuths(ctx, auths, provider, model, now)
	if err != nil {
		return nil, err
	}
	available = preferCodexWebsocketAuths(ctx, provider, available)
	return available[0], nil
}

// IsAuthAvailableForModel reports whether auth is eligible for selection on model at now.
func IsAuthAvailableForModel(auth *Auth, model string, now time.Time) bool {
	blocked, _, _ := isAuthBlockedForModel(auth, model, now)
	return !blocked
}

func isAuthBlockedForModel(auth *Auth, model string, now time.Time) (bool, blockReason, time.Time) {
	return isAuthBlockedForModelForRequest(nil, auth, model, now)
}

func isAuthBlockedForModelForRequest(ctx context.Context, auth *Auth, model string, now time.Time, clientHeaders ...http.Header) (bool, blockReason, time.Time) {
	return isAuthBlockedForModelWithOptions(ctx, auth, model, now, false, clientHeaders...)
}

func isAuthBlockedForModelWithOptions(ctx context.Context, auth *Auth, model string, now time.Time, ignoreTokenExpiry bool, clientHeaders ...http.Header) (bool, blockReason, time.Time) {
	if auth == nil {
		return true, blockReasonOther, time.Time{}
	}
	if UsesPublishedCredentialModels(auth.Provider) {
		model = resolveAuthModelKeys(auth, model, auth.ModelStates, identityModelState).Current
	}
	if auth.Disabled || auth.Status == StatusDisabled {
		return true, blockReasonDisabled, time.Time{}
	}
	if codexRefreshMissingAccessForRequest(ctx, auth, clientHeaders...) {
		return true, blockReasonOther, time.Time{}
	}
	if hasUnauthorizedAuthFailure(auth) {
		return true, blockReasonOther, time.Time{}
	}
	if !ignoreTokenExpiry {
		if exp, ok := auth.AccessTokenExpirationTimeForRequest(ctx, clientHeaders...); ok && !exp.IsZero() && !exp.After(now) {
			return true, blockReasonOther, time.Time{}
		}
	}
	if authForce := effectiveAuthForceUntil(auth); authForce.After(now) && auth.NextRetryAfter.After(now) {
		next := authForce
		if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(next) {
			next = auth.Quota.NextRecoverAt
		}
		if model != "" && len(auth.ModelStates) > 0 {
			modelKey := canonicalModelLookupKey(model)
			for stateModel, state := range auth.ModelStates {
				if state == nil || modelStateLookupKey(auth, stateModel) != modelKey {
					continue
				}
				if state.Status == StatusDisabled {
					return true, blockReasonDisabled, time.Time{}
				}
				stateBlocked, _, stateNext := availabilityBlock(state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now)
				if stateBlocked && stateNext.After(next) {
					next = stateNext
				}
			}
		}
		return true, blockReasonCooldown, next
	}
	if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
		credNext := auth.Quota.NextRecoverAt
		if model != "" && len(auth.ModelStates) > 0 {
			modelKey := canonicalModelLookupKey(model)
			for stateModel, state := range auth.ModelStates {
				if state == nil || modelStateLookupKey(auth, stateModel) != modelKey {
					continue
				}
				if state.Status == StatusDisabled {
					return true, blockReasonDisabled, time.Time{}
				}
				stateBlocked, _, next := availabilityBlock(state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now)
				if stateBlocked && next.After(credNext) {
					credNext = next
				}
			}
		}
		return true, blockReasonCooldown, credNext
	}
	if !auth.credentialRetryAfter.IsZero() && auth.credentialRetryAfter.After(now) {
		credNext := auth.credentialRetryAfter
		if model != "" && len(auth.ModelStates) > 0 {
			modelKey := canonicalModelLookupKey(model)
			for stateModel, state := range auth.ModelStates {
				if state == nil || modelStateLookupKey(auth, stateModel) != modelKey {
					continue
				}
				if state.Status == StatusDisabled {
					return true, blockReasonDisabled, time.Time{}
				}
				stateBlocked, _, next := availabilityBlock(state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now)
				if stateBlocked && next.After(credNext) {
					credNext = next
				}
			}
		}
		return true, blockReasonOther, credNext
	}
	unavailable := codexRefreshUnavailableForRequest(ctx, auth, now, clientHeaders...)
	if unavailable && isOrphanedAuthUnavailable(auth, now) {
		unavailable = false
	}
	if model != "" {
		if len(auth.ModelStates) > 0 {
			modelKey := canonicalModelLookupKey(model)
			matched := false
			blocked := false
			blockedReason := blockReasonNone
			nextRetry := time.Time{}
			for stateModel, state := range auth.ModelStates {
				if state == nil || modelStateLookupKey(auth, stateModel) != modelKey {
					continue
				}
				matched = true
				if state.Status == StatusDisabled {
					return true, blockReasonDisabled, time.Time{}
				}
				stateBlocked, reason, next := availabilityBlock(state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now)
				if !stateBlocked {
					continue
				}
				if next.IsZero() {
					return true, reason, time.Time{}
				}
				if !blocked || next.After(nextRetry) || (next.Equal(nextRetry) && reason == blockReasonCooldown) {
					blocked = true
					blockedReason = reason
					nextRetry = next
				}
			}
			if matched {
				return blocked, blockedReason, nextRetry
			}
			return false, blockReasonNone, time.Time{}
		}
		return availabilityBlock(unavailable, auth.Quota.Exceeded, auth.NextRetryAfter, auth.Quota.NextRecoverAt, now)
	}
	quotaExceeded := auth.Quota.Exceeded
	// When model is empty and the credential has individual model states, auth.Quota.Exceeded
	// is an aggregate of single-model quota cooldowns (reason "quota"). As long as the credential
	// itself is not unavailable (not all models failed) and not under a credential-wide quota,
	// do not treat individual model cooldowns as blocking the entire credential.
	if len(auth.ModelStates) > 0 && auth.Quota.Reason != "credential_quota" && !unavailable {
		quotaExceeded = false
	}
	return availabilityBlock(unavailable, quotaExceeded, auth.NextRetryAfter, auth.Quota.NextRecoverAt, now)
}

func availabilityBlock(unavailable, quotaExceeded bool, nextRetryAfter, nextRecoverAt, now time.Time) (bool, blockReason, time.Time) {
	if !unavailable && !quotaExceeded {
		return false, blockReasonNone, time.Time{}
	}

	hasRecoveryTime := !nextRetryAfter.IsZero() || !nextRecoverAt.IsZero()
	var next time.Time
	for _, candidate := range []time.Time{nextRetryAfter, nextRecoverAt} {
		if candidate.After(now) && (next.IsZero() || candidate.After(next)) {
			next = candidate
		}
	}
	if !next.IsZero() {
		if quotaExceeded {
			return true, blockReasonCooldown, next
		}
		return true, blockReasonOther, next
	}
	if hasRecoveryTime {
		return false, blockReasonNone, time.Time{}
	}
	return true, blockReasonOther, time.Time{}
}

// SessionAffinitySelector wraps another selector with session-sticky behavior.
// It extracts session ID from multiple sources and maintains session-to-auth
// mappings with automatic failover when the bound auth becomes unavailable.
type SessionAffinitySelector struct {
	fallback            Selector
	cache               *SessionCache
	matcher             *cliproxysession.MerklePrefixMatcher
	subagentAffinity    bool
	rebindOnQuotaOnly   bool
	rebindOnNever       bool
	rebindOnNeverModels atomic.Pointer[SessionRebindModels]
	startedAtMu         sync.RWMutex
	startedAt           time.Time
	startedAtOverridden bool
}

const (
	// SessionAffinityRebindOnAny rebinds the session on any credential-attributed failure (default).
	SessionAffinityRebindOnAny = "any"
	// SessionAffinityRebindOnQuota preserves the existing session binding across transient failures
	// and only rebinds on quota, auth, model-support, or permanent unavailability.
	SessionAffinityRebindOnQuota = "quota"
	// SessionAffinityRebindOnNever preserves the existing session binding across all failures
	// and refuses to fail over a bound session to another credential.
	SessionAffinityRebindOnNever = "never"
)

func normalizeSessionAffinityRebindOn(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case SessionAffinityRebindOnQuota:
		return SessionAffinityRebindOnQuota
	case SessionAffinityRebindOnNever:
		return SessionAffinityRebindOnNever
	default:
		return SessionAffinityRebindOnAny
	}
}

// NormalizeSessionAffinityRebindOnModels normalizes, deduplicates, and sorts
// model names for per-model session-affinity "never" rebind overrides.
func NormalizeSessionAffinityRebindOnModels(models []string) []string {
	if len(models) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(models))
	out := make([]string, 0, len(models))
	for _, model := range models {
		key := canonicalModelLookupKey(model)
		if key == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}

// SessionRebindModels is an immutable policy for model-specific sticky bindings.
type SessionRebindModels struct{ models map[string]struct{} }

// NewSessionRebindModels compiles model names with the same canonicalization as routing.
func NewSessionRebindModels(models []string) SessionRebindModels {
	normalized := NormalizeSessionAffinityRebindOnModels(models)
	if len(normalized) == 0 {
		return SessionRebindModels{}
	}
	set := make(map[string]struct{}, len(normalized))
	for _, modelKey := range normalized {
		set[modelKey] = struct{}{}
	}
	return SessionRebindModels{models: set}
}

// SetRebindOnModels atomically replaces the per-model "never" rebind list
// while preserving active session bindings.
func (s *SessionAffinitySelector) SetRebindOnModels(models []string) {
	if s == nil {
		return
	}
	compiled := NewSessionRebindModels(models)
	s.rebindOnNeverModels.Store(&compiled)
}

func (s *SessionAffinitySelector) hasPerModelRebindNever() bool {
	if s == nil {
		return false
	}
	modelsPtr := s.rebindOnNeverModels.Load()
	return modelsPtr != nil && len(modelsPtr.models) > 0
}

func (s *SessionAffinitySelector) isPerModelRebindNever(model string) bool {
	if s == nil {
		return false
	}
	modelsPtr := s.rebindOnNeverModels.Load()
	if modelsPtr == nil || len(modelsPtr.models) == 0 {
		return false
	}
	return (*modelsPtr).Mode("", model) == SessionAffinityRebindOnNever
}

func (s *SessionAffinitySelector) rebindNeverForModel(model string) bool {
	if s == nil {
		return false
	}
	if s.rebindOnNever {
		return true
	}
	return s.isPerModelRebindNever(model)
}

func sessionAffinityResultModel(res Result) string {
	if res.Options.Metadata != nil {
		if raw, ok := res.Options.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey].(string); ok && strings.TrimSpace(raw) != "" {
			return raw
		}
	}
	if strings.TrimSpace(res.RouteModel) != "" {
		return res.RouteModel
	}
	return res.Model
}

type sessionAffinityTransientAuthIDsKey struct{}

func withSessionAffinityTransientAuthIDs(ctx context.Context, authIDs map[string]struct{}) context.Context {
	if len(authIDs) == 0 {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sessionAffinityTransientAuthIDsKey{}, authIDs)
}

func sessionAffinityTransientAuthIDsFromContext(ctx context.Context) map[string]struct{} {
	if ctx == nil {
		return nil
	}
	authIDs, _ := ctx.Value(sessionAffinityTransientAuthIDsKey{}).(map[string]struct{})
	return authIDs
}

func shouldRebindSessionAffinityOnError(err *Error) bool {
	if err == nil || shouldSkipCredentialCooldown(err) {
		return false
	}
	if isModelSupportResultError(err) || isCloudflareChallengeResultError(err) || isInvalidGrantResultError(err) || isCreditBalanceTooLowResultError(err) {
		return true
	}
	switch statusCodeFromResult(err) {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests:
		return true
	default:
		return false
	}
}

func isAuthBlockedByQuotaOrAuthForModel(auth *Auth, model string, now time.Time) bool {
	return isAuthBlockedByQuotaOrAuthForModelForRequest(nil, auth, model, now)
}

func isAuthBlockedByQuotaOrAuthForModelForRequest(ctx context.Context, auth *Auth, model string, now time.Time, clientHeaders ...http.Header) bool {
	return SessionBindingForRequest(ctx, auth, model, now, SessionCredentialAvailability{}, clientHeaders...) == SessionAllowRebind
}

type SessionBindingDecision uint8

const (
	SessionKeepBinding SessionBindingDecision = iota
	SessionTemporarilyAvoid
	SessionAllowRebind
)

// SessionTokenExpiry holds request-specific deadlines without retaining either
// token in a scheduling projection. A zero deadline means unknown.
type SessionTokenExpiry struct {
	active, outer time.Time
	useSIWC       bool
}

// SessionTokenExpiry resolves the same JWT and partition deadlines as a full
// credential. Older tokenless projections may only have an expiry field.
func (a *Auth) SessionTokenExpiry() SessionTokenExpiry {
	active, _ := a.AccessTokenExpirationTime()
	if IsCodexUseSIWC(a) {
		outer, _ := a.OuterAccessTokenExpirationTime()
		return SessionTokenExpiry{active: active, outer: outer, useSIWC: true}
	}
	if active.IsZero() {
		active, _ = a.ExpirationTime()
	}
	return SessionTokenExpiry{active: active}
}

// ForRequest selects the same partition as AccessTokenExpirationTimeForRequest.
func (e SessionTokenExpiry) ForRequest(ctx context.Context, headers ...http.Header) time.Time {
	if e.useSIWC && IsCodexClientRequest(ctx, headers...) {
		return e.outer
	}
	return e.active
}

// SessionCredentialAvailability carries acquisition state from a projected credential.
type SessionCredentialAvailability struct {
	RefreshBlocked bool
	ExpiresAt      time.Time
}

// SessionBindingForRequest separates temporary unavailability from a reason to reassign a binding.
func SessionBindingForRequest(ctx context.Context, auth *Auth, model string, now time.Time, host SessionCredentialAvailability, clientHeaders ...http.Header) SessionBindingDecision {
	if auth == nil || auth.Disabled || auth.Status == StatusDisabled || (!host.ExpiresAt.IsZero() && !host.ExpiresAt.After(now)) {
		return SessionAllowRebind
	}
	if host.RefreshBlocked && shouldRebindSessionAffinityOnError(auth.LastError) {
		return SessionAllowRebind
	}
	if codexRefreshMissingAccessForRequest(ctx, auth, clientHeaders...) || hasUnauthorizedAuthFailure(auth) {
		return SessionAllowRebind
	}
	if expiry, ok := auth.AccessTokenExpirationTimeForRequest(ctx, clientHeaders...); ok && !expiry.After(now) && !expiry.IsZero() {
		return SessionAllowRebind
	}
	blocked, _, _ := isAuthBlockedForModelForRequest(ctx, auth, model, now, clientHeaders...)
	globalBlock := auth.Unavailable && (auth.NextRetryAfter.IsZero() || auth.NextRetryAfter.After(now)) && !isAggregatedModelStatesUnavailable(auth, now)
	if !blocked && !host.RefreshBlocked && !globalBlock {
		return SessionKeepBinding
	}
	if sessionHasRebindState(ctx, auth, model, now, clientHeaders...) {
		return SessionAllowRebind
	}
	return SessionTemporarilyAvoid
}

func sessionHasRebindState(ctx context.Context, auth *Auth, model string, now time.Time, clientHeaders ...http.Header) bool {
	if UsesPublishedCredentialModels(auth.Provider) {
		model = resolveAuthModelKeys(auth, model, auth.ModelStates, identityModelState).Current
	}
	if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && (auth.Quota.NextRecoverAt.IsZero() || auth.Quota.NextRecoverAt.After(now)) {
		return true
	}
	if authForce := effectiveAuthForceUntil(auth); authForce.After(now) && auth.NextRetryAfter.After(now) {
		if auth.quotaForceCooldownUntil.After(now) || auth.credQuotaForceUntil.After(now) ||
			auth.authCredentialRebindUntil.After(now) || auth.nonAuthCredentialRebindUntil.After(now) {
			return true
		}
		forceLastErr := auth.LastError
		if auth.nonAuthCredentialRetryAfter.After(now) && auth.nonAuthCredentialLastError != nil &&
			!authForce.After(auth.nonAuthCredentialRetryAfter) {
			forceLastErr = auth.nonAuthCredentialLastError
		}
		if forceLastErr == nil || shouldRebindSessionAffinityOnError(forceLastErr) {
			return true
		}
	}
	if !auth.credentialRetryAfter.IsZero() && auth.credentialRetryAfter.After(now) {
		// Any credentialRetryAfter extending past nonAuthCredentialRetryAfter
		// (including when nonAuthCredentialRetryAfter is zero or already expired)
		// originates from a refresh-clearable 401/invalid_grant credential failure.
		if auth.credentialRetryAfter.After(auth.nonAuthCredentialRetryAfter) {
			return true
		}
		if auth.authCredentialRebindUntil.After(now) || auth.nonAuthCredentialRebindUntil.After(now) {
			return true
		}
		if auth.nonAuthCredentialLastError == nil || shouldRebindSessionAffinityOnError(auth.nonAuthCredentialLastError) {
			return true
		}
	}
	if model != "" && len(auth.ModelStates) > 0 {
		modelKey := canonicalModelLookupKey(model)
		for stateModel, state := range auth.ModelStates {
			if state == nil || modelStateLookupKey(auth, stateModel) != modelKey {
				continue
			}
			if state.Status == StatusDisabled {
				return true
			}
			if isStateBlockedByQuotaOrAuth(state.Unavailable, state.Quota, state.NextRetryAfter, state.LastError, now) {
				return true
			}
		}
		unavailable := codexRefreshUnavailableForRequest(ctx, auth, now, clientHeaders...)
		if unavailable && isOrphanedAuthUnavailable(auth, now) {
			unavailable = false
		}
		if !unavailable || isAggregatedModelStatesUnavailable(auth, now) {
			return false
		}
		quota := auth.Quota
		if auth.Quota.Reason != "credential_quota" && hasAnyModelStateQuotaExceeded(auth) {
			// Clear the full aggregated quota state (including NextRecoverAt) so another
			// model's recovery window cannot keep this model blocked after auth cooldown expires.
			quota = QuotaState{}
		}
		authBlocked, _, _ := availabilityBlock(unavailable, quota.Exceeded, auth.NextRetryAfter, quota.NextRecoverAt, now)
		if !authBlocked {
			return false
		}
		authLastErr := auth.LastError
		if auth.nonAuthCredentialRetryAfter.After(now) && auth.nonAuthCredentialLastError != nil &&
			!auth.NextRetryAfter.IsZero() && !auth.NextRetryAfter.After(auth.nonAuthCredentialRetryAfter) {
			authLastErr = auth.nonAuthCredentialLastError
		}
		return isStateBlockedByQuotaOrAuth(unavailable, quota, auth.NextRetryAfter, authLastErr, now)
	}
	quota := auth.Quota
	unavailable := codexRefreshUnavailableForRequest(ctx, auth, now, clientHeaders...)
	if unavailable && isOrphanedAuthUnavailable(auth, now) {
		unavailable = false
	}
	if len(auth.ModelStates) > 0 && auth.Quota.Reason != "credential_quota" && !unavailable {
		quota = QuotaState{}
	}
	authLastErr := auth.LastError
	if auth.nonAuthCredentialRetryAfter.After(now) && auth.nonAuthCredentialLastError != nil &&
		!auth.NextRetryAfter.IsZero() && !auth.NextRetryAfter.After(auth.nonAuthCredentialRetryAfter) {
		authLastErr = auth.nonAuthCredentialLastError
	}
	return isStateBlockedByQuotaOrAuth(unavailable, quota, auth.NextRetryAfter, authLastErr, now)
}

// isAggregatedModelStatesUnavailable reports whether auth.Unavailable / auth.NextRetryAfter
// is explained solely by updateAggregatedAvailability aggregating auth.ModelStates,
// rather than an independent auth-level block.
func isAggregatedModelStatesUnavailable(auth *Auth, now time.Time) bool {
	if auth == nil || len(auth.ModelStates) == 0 {
		return false
	}
	hasState := false
	hasDisabled := false
	earliestRetry := time.Time{}
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		hasState = true
		if state.Status == StatusDisabled {
			hasDisabled = true
			continue
		}
		if state.Unavailable && state.NextRetryAfter.After(now) {
			if earliestRetry.IsZero() || state.NextRetryAfter.Before(earliestRetry) {
				earliestRetry = state.NextRetryAfter
			}
			continue
		}
		return false
	}
	if !hasState {
		return false
	}
	if !earliestRetry.IsZero() {
		return auth.NextRetryAfter.Equal(earliestRetry)
	}
	return hasDisabled && auth.NextRetryAfter.IsZero()
}

func hasAnyModelStateQuotaExceeded(auth *Auth) bool {
	if auth == nil {
		return false
	}
	for _, state := range auth.ModelStates {
		if state != nil && state.Quota.Exceeded {
			return true
		}
	}
	return false
}

func isStateBlockedByQuotaOrAuth(unavailable bool, quota QuotaState, nextRetryAfter time.Time, lastErr *Error, now time.Time) bool {
	if quota.Exceeded && (quota.NextRecoverAt.IsZero() || quota.NextRecoverAt.After(now)) {
		return true
	}
	blocked, _, _ := availabilityBlock(unavailable, quota.Exceeded, nextRetryAfter, quota.NextRecoverAt, now)
	if !blocked {
		return lastErr != nil && shouldRebindSessionAffinityOnError(lastErr)
	}
	if lastErr != nil {
		return shouldRebindSessionAffinityOnError(lastErr)
	}
	return nextRetryAfter.IsZero() && quota.NextRecoverAt.IsZero()
}

func (s *SessionAffinitySelector) shouldPreserveBindingWhenUnavailable(ctx context.Context, candidates []*Auth, model string, opts cliproxyexecutor.Options, authID string, now time.Time) bool {
	if s == nil || (!s.rebindOnQuotaOnly && !s.rebindNeverForModel(model)) || authID == "" {
		return false
	}
	if ctx != nil {
		if validated, _ := ctx.Value(prevalidatedAuthCandidatesKey{}).(bool); validated {
			transientAuthIDs := sessionAffinityTransientAuthIDsFromContext(ctx)
			_, ok := transientAuthIDs[authID]
			return ok
		}
	}
	for _, candidate := range candidates {
		if candidate != nil && candidate.ID == authID {
			return !isAuthBlockedByQuotaOrAuthForAntigravityRequest(ctx, candidate, model, model, opts, nil, now, opts.Headers)
		}
	}
	return false
}

func (s *SessionAffinitySelector) unavailableBoundAuthError(ctx context.Context, candidates []*Auth, model string, opts cliproxyexecutor.Options, authID string, now time.Time) *Error {
	if s.shouldPreserveBindingWhenUnavailable(ctx, candidates, model, opts, authID, now) {
		return &Error{
			Code:       "session_auth_retry",
			Message:    "bound session credential is transiently unavailable",
			Retryable:  true,
			HTTPStatus: http.StatusServiceUnavailable,
		}
	}
	return &Error{
		Code:       "session_auth_unavailable",
		Message:    "bound session credential is unavailable",
		Retryable:  false,
		HTTPStatus: http.StatusTooManyRequests,
	}
}

// SessionAffinityConfig configures the session affinity selector.
type SessionAffinityConfig struct {
	Fallback         Selector
	TTL              time.Duration
	SubagentAffinity *bool
	RebindOn         string
	RebindOnModels   []string
}

// NewSessionAffinitySelector creates a new session-aware selector.
func NewSessionAffinitySelector(fallback Selector) *SessionAffinitySelector {
	return NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: fallback,
		TTL:      time.Hour,
	})
}

// NewSessionAffinitySelectorWithConfig creates a selector with custom configuration.
func NewSessionAffinitySelectorWithConfig(cfg SessionAffinityConfig) *SessionAffinitySelector {
	if cfg.Fallback == nil {
		cfg.Fallback = &RoundRobinSelector{}
	}
	if cfg.TTL <= 0 {
		cfg.TTL = time.Hour
	}
	subagentAffinity := true
	if cfg.SubagentAffinity != nil {
		subagentAffinity = *cfg.SubagentAffinity
	}
	rebindMode := normalizeSessionAffinityRebindOn(cfg.RebindOn)
	cache := NewSessionCache(cfg.TTL)
	selector := &SessionAffinitySelector{
		fallback:          cfg.Fallback,
		cache:             cache,
		matcher:           cliproxysession.NewMerklePrefixMatcher(cfg.TTL),
		subagentAffinity:  subagentAffinity,
		rebindOnQuotaOnly: rebindMode == SessionAffinityRebindOnQuota,
		rebindOnNever:     rebindMode == SessionAffinityRebindOnNever,
		startedAt:         cache.now(),
	}
	cache.protectModel = selector.isPerModelRebindNever
	selector.SetRebindOnModels(cfg.RebindOnModels)
	return selector
}

func (s *SessionAffinitySelector) now() time.Time {
	if s != nil && s.cache != nil {
		return s.cache.now()
	}
	return time.Now()
}

func (s *SessionAffinitySelector) hostStartedAt() time.Time {
	if s == nil {
		return time.Time{}
	}
	s.startedAtMu.RLock()
	defer s.startedAtMu.RUnlock()
	return s.startedAt
}

func (s *SessionAffinitySelector) inheritHostStartedAt(startedAt time.Time) {
	if s == nil || startedAt.IsZero() {
		return
	}
	s.startedAtMu.Lock()
	defer s.startedAtMu.Unlock()
	if s.startedAtOverridden {
		return
	}
	s.startedAt = startedAt
}

func (s *SessionAffinitySelector) setNowFuncForTest(nowFunc func() time.Time, startedAt time.Time) {
	if s == nil {
		return
	}
	if s.cache != nil {
		s.cache.mu.Lock()
		s.cache.nowFunc = nowFunc
		s.cache.mu.Unlock()
	}
	s.startedAtMu.Lock()
	if !startedAt.IsZero() {
		s.startedAt = startedAt
		s.startedAtOverridden = true
	} else if nowFunc != nil {
		s.startedAt = nowFunc()
		s.startedAtOverridden = true
	}
	s.startedAtMu.Unlock()
}

// Trees returns a backward-compatible in-memory session tree store.
// Deprecated: Session tree management has moved to Home.
func (s *SessionAffinitySelector) Trees() *cliproxysession.InMemorySessionTreeStore {
	return cliproxysession.NewInMemorySessionTreeStore(0, time.Hour)
}

// Pick selects an auth with session affinity when possible.
// Explicit Claude Code, Codex, OpenCode, pi, and request-body session signals
// are absolute authority. Requests without those signals use the Merkle LCP
// matcher before retaining the legacy derived/hash fallback behavior.
//
// An established binding outranks credential priority: a bound credential that is still
// available is reused even when a higher-priority credential recovers. Credential priority
// applies to cold bindings, requests without a session, and genuine bound-credential
// failover, so the fallback selector only ever receives the highest available priority tier.
//
// Note: The cache key includes provider, session ID, and model to handle cases where
// a session uses multiple models (e.g., gemini-2.5-pro and gemini-3-flash-preview)
// that may be supported by different auth credentials, and to avoid cross-provider conflicts.
func (s *SessionAffinitySelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (selected *Auth, errPick error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if errContext := ctx.Err(); errContext != nil {
		return nil, errContext
	}
	var reservation *weightedReservation
	// Local bindings complete inside Pick; failed selections release speculative credit.
	defer func() { reservation.finish(selected != nil && errPick == nil) }()
	entry := selectorLogEntry(ctx)
	if isCountTokensOperationMetadata(opts.Metadata) {
		now := time.Now()
		availabilityCandidates := auths
		if _, weighted := s.fallback.(*WeightedRoundRobinSelector); weighted {
			availabilityCandidates = positiveWeightAuths(auths)
		}
		fallbackAuths, errAvailable := getSelectorAvailableAuths(ctx, availabilityCandidates, provider, model, now)
		if errAvailable != nil {
			return nil, errAvailable
		}
		return s.pickWithAffinityReservation(ctx, provider, model, opts, fallbackAuths, nil, &reservation)
	}

	canPropagateSelectionID := opts.Metadata != nil
	if opts.Metadata == nil {
		opts.Metadata = make(map[string]any)
	}
	opts.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey] = provider
	opts.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] = model

	isKeepalive := isAntigravityPromptCacheKeepalive(provider, auths, opts)
	if isKeepalive {
		opts.Metadata[antigravityKeepaliveMetadataKey] = true
	}

	// Explicit harness identities are absolute authority. The LCP matcher is only
	// consulted when no header, body, or execution-session identity is present.
	explicitID, explicitFallbackID, explicitAliasIDs := extractExplicitSessionIDsWithAliases(opts.Headers, opts.OriginalRequest, opts.Metadata)
	if explicitID == "" {
		if auth, handled, errLCP := s.pickLCP(ctx, provider, model, opts, auths, entry, &reservation, isKeepalive, canPropagateSelectionID); handled || errLCP != nil {
			return auth, errLCP
		}
	} else if opts.Metadata != nil {
		delete(opts.Metadata, cliproxyexecutor.LCPAffinitySessionIDMetadataKey)
		delete(opts.Metadata, cliproxyexecutor.LCPAccessGenerationMetadataKey)
		delete(opts.Metadata, lcpAntigravityMirrorMetadataKey)
		delete(opts.Metadata, lcpAntigravityMirrorGenerationMetadataKey)
		delete(opts.Metadata, lcpSkipOnResultTouchMetadataKey)
		delete(opts.Metadata, lcpReleaseGenerationMetadataKey)
		delete(opts.Metadata, cliproxyexecutor.IsCompactionMetadataKey)
		delete(opts.Metadata, cliproxyexecutor.NodeKindMetadataKey)
		if explicitFallbackID != "" {
			opts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey] = cliproxysession.BoundSessionIdentity(explicitFallbackID)
		} else {
			delete(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
		}
		if isFork, ok := opts.Metadata[cliproxyexecutor.IsForkMetadataKey].(bool); !ok || !isFork {
			delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
		}
	}

	isExplicitSession := explicitID != ""
	primaryID, fallbackID := explicitID, explicitFallbackID
	if primaryID == "" {
		primaryID, fallbackID = extractSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	}
	var aliasIDs []string
	if primaryID != "" {
		primaryID = cliproxysession.BoundSessionIdentity(primaryID)
		if fallbackID != "" {
			fallbackID = cliproxysession.BoundSessionIdentity(fallbackID)
		}
		for _, rawAlias := range explicitAliasIDs {
			bounded := cliproxysession.BoundSessionIdentity(rawAlias)
			if bounded == "" || bounded == primaryID || bounded == fallbackID {
				continue
			}
			aliasIDs = mergeSessionAliases(aliasIDs, bounded)
		}
		if opts.Metadata != nil {
			opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = primaryID
		}
	}
	now := s.now()
	availabilityCandidates := auths
	if _, weighted := s.fallback.(*WeightedRoundRobinSelector); weighted {
		availabilityCandidates = positiveWeightAuths(auths)
	}
	if primaryID == "" {
		if isKeepalive {
			entry.Debugf("session-affinity: keepalive has no session ID, refusing unbound routing | provider=%s model=%s", provider, model)
			return nil, unboundKeepaliveError()
		}
		fallbackAuths, errAvailable := getSelectorAvailableAuths(ctx, availabilityCandidates, provider, model, now)
		if errAvailable != nil {
			return nil, errAvailable
		}
		entry.Debugf("session-affinity: no session ID extracted, falling back to default selector | provider=%s model=%s", provider, model)
		return s.pickWithAffinityReservation(ctx, provider, model, opts, fallbackAuths, nil, &reservation)
	}

	// A single availability pass serves both lookups: the bound credential is validated against
	// every priority tier, while the fallback selector keeps seeing only the highest tier.
	available, err := getSelectorAvailableAuthsAcrossPriorities(ctx, availabilityCandidates, provider, model, now)
	if err != nil && !s.rebindNeverForModel(model) && !isKeepalive {
		return nil, err
	}
	fallbackAuths := highestPriorityAuths(available)

	modelKey := canonicalModelKey(model)
	callerScope := sessionMetadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	canonicalID := primaryID
	cacheKey := sessionAffinityCacheKey(provider, primaryID, modelKey, callerScope)
	canonicalCacheKey := cacheKey
	aliasKeys := make([]string, 0, len(aliasIDs))
	for _, aliasID := range aliasIDs {
		aliasKeys = append(aliasKeys, sessionAffinityCacheKey(provider, aliasID, modelKey, callerScope))
	}
	adoptCanonicalSessionID := func(matchedSessionID string, matchedAliases []string) bool {
		matchedSessionID = strings.TrimSpace(matchedSessionID)
		if matchedSessionID == "" || matchedSessionID == canonicalID {
			return false
		}
		// Distinguish account affinity hit from identity equivalence: only promote
		// binding.sessionID when the incoming request did not use a higher-priority
		// explicit header override and its primary SessionID is a verified FNV-1a64
		// reverse alias of binding.sessionID ("session:<cascade>").
		if !cliproxysession.IsVerifiedAntigravityFNVAlias(matchedSessionID, primaryID) {
			return false
		}
		mergedAliases := mergeSessionAliases(aliasIDs, canonicalID)
		if len(matchedAliases) > 0 {
			mergedAliases = mergeSessionAliases(mergedAliases, matchedAliases...)
		}
		aliasIDs = compactBindingAliasSessionIDs(matchedSessionID, mergedAliases)
		canonicalID = matchedSessionID
		canonicalCacheKey = sessionAffinityCacheKey(provider, canonicalID, modelKey, callerScope)
		aliasKeys = aliasKeys[:0]
		for _, aliasID := range aliasIDs {
			aliasKeys = append(aliasKeys, sessionAffinityCacheKey(provider, aliasID, modelKey, callerScope))
		}
		if opts.Metadata != nil {
			opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = canonicalID
		}
		return true
	}
	aliasAffinityOnly := false
	isFork := false
	if opts.Metadata != nil {
		if forkFlag, ok := opts.Metadata[cliproxyexecutor.IsForkMetadataKey].(bool); ok && forkFlag {
			isFork = true
		}
	}
	isSubagent := !isFork && isSubagentSession(primaryID, fallbackID)
	fallbackKey := ""
	if fallbackID != "" && fallbackID != primaryID {
		fallbackKey = sessionAffinityCacheKey(provider, fallbackID, modelKey, callerScope)
	}
	startEpoch := s.cache.InvalidationEpoch()
	bind := func(authID string, recordSelection bool, crossAccount bool, providerHint ...string) {
		var aliasCandidates []sessionAliasCandidate
		if !aliasAffinityOnly && len(aliasKeys) > 0 {
			// Pass candidate aliases into SessionCache so ownership checks run
			// atomically under c.mu.Lock() and racing explicit session headers
			// sharing a body cascade_id can never steal or merge each other's
			// canonical binding groups.
			aliasCandidates = make([]sessionAliasCandidate, 0, len(aliasKeys))
			for idx, aliasKey := range aliasKeys {
				aliasID := aliasIDs[idx]
				aliasCandidates = append(aliasCandidates, sessionAliasCandidate{
					sessionID:           aliasID,
					cacheKey:            aliasKey,
					verifiedSameSession: cliproxysession.IsVerifiedAntigravityFNVAlias(canonicalID, aliasID),
				})
			}
		}
		primaryKeys := make([]string, 0, 3)
		primaryKeySessionIDs := make(map[string]string, 3)
		primaryKeys = append(primaryKeys, canonicalCacheKey)
		primaryKeySessionIDs[canonicalCacheKey] = canonicalID
		if cacheKey != canonicalCacheKey {
			primaryKeys = append(primaryKeys, cacheKey)
			primaryKeySessionIDs[cacheKey] = primaryID
		}
		if fallbackKey != "" && !isSubagent && !isFork {
			primaryKeys = append(primaryKeys, fallbackKey)
			primaryKeySessionIDs[fallbackKey] = fallbackID
		}
		var bindingProvider string
		if !recordSelection && len(providerHint) > 0 {
			// Preserve the matched binding's own provider on refusal/preservation writebacks
			// instead of inferring a different provider from whether a cooling auth is in auths.
			bindingProvider = canonicalSchedulingProvider(providerHint[0])
			if bindingProvider == "" {
				bindingProvider = canonicalSchedulingProvider(provider)
			}
		} else {
			bindingProvider = canonicalSchedulingProvider(provider)
			for _, candidate := range auths {
				if candidate != nil && candidate.ID == authID {
					if candidateProvider := canonicalSchedulingProvider(executorKeyFromAuth(candidate)); candidateProvider != "" {
						bindingProvider = candidateProvider
					}
					break
				}
			}
		}
		guardedSessionIDs := make([]string, 0, 3+len(aliasIDs))
		guardedSessionIDs = append(guardedSessionIDs, canonicalID)
		if primaryID != canonicalID {
			guardedSessionIDs = append(guardedSessionIDs, primaryID)
		}
		if fallbackID != "" && fallbackID != primaryID && !isSubagent && !isFork {
			guardedSessionIDs = append(guardedSessionIDs, fallbackID)
		}
		guardedSessionIDs = append(guardedSessionIDs, aliasIDs...)
		if !recordSelection {
			s.cache.setAliasesWithCrossAccountPreserveForeignOwnersIfEpoch(authID, bindingProvider, canonicalID, canonicalCacheKey, crossAccount, primaryKeys, primaryKeySessionIDs, aliasCandidates, startEpoch, guardedSessionIDs, callerScope)
			return
		}
		s.cache.setSessionAliasesPreserveForeignOwnersIfEpoch(authID, bindingProvider, canonicalID, canonicalCacheKey, crossAccount, primaryKeys, primaryKeySessionIDs, aliasCandidates, startEpoch, guardedSessionIDs, callerScope)
	}
	explicitBindParams := func(authID string) (string, []string, map[string]string, []sessionAliasCandidate, []string) {
		var aliasCandidates []sessionAliasCandidate
		if !aliasAffinityOnly && len(aliasKeys) > 0 {
			aliasCandidates = make([]sessionAliasCandidate, 0, len(aliasKeys))
			for idx, aliasKey := range aliasKeys {
				aliasID := aliasIDs[idx]
				aliasCandidates = append(aliasCandidates, sessionAliasCandidate{
					sessionID:           aliasID,
					cacheKey:            aliasKey,
					verifiedSameSession: cliproxysession.IsVerifiedAntigravityFNVAlias(canonicalID, aliasID),
				})
			}
		}
		primaryKeys := make([]string, 0, 3)
		primaryKeySessionIDs := make(map[string]string, 3)
		primaryKeys = append(primaryKeys, canonicalCacheKey)
		primaryKeySessionIDs[canonicalCacheKey] = canonicalID
		if cacheKey != canonicalCacheKey {
			primaryKeys = append(primaryKeys, cacheKey)
			primaryKeySessionIDs[cacheKey] = primaryID
		}
		if fallbackKey != "" && !isSubagent && !isFork {
			primaryKeys = append(primaryKeys, fallbackKey)
			primaryKeySessionIDs[fallbackKey] = fallbackID
		}
		bindingProvider := canonicalSchedulingProvider(provider)
		lookupBindingProvider := func(list []*Auth) bool {
			for _, candidate := range list {
				if candidate != nil && candidate.ID == authID {
					if candidateProvider := canonicalSchedulingProvider(executorKeyFromAuth(candidate)); candidateProvider != "" {
						bindingProvider = candidateProvider
					}
					return true
				}
			}
			return false
		}
		if !lookupBindingProvider(available) && !lookupBindingProvider(availabilityCandidates) {
			lookupBindingProvider(auths)
		}
		guardedSessionIDs := make([]string, 0, 3+len(aliasIDs))
		guardedSessionIDs = append(guardedSessionIDs, canonicalID)
		if primaryID != canonicalID {
			guardedSessionIDs = append(guardedSessionIDs, primaryID)
		}
		if fallbackID != "" && fallbackID != primaryID && !isSubagent && !isFork {
			guardedSessionIDs = append(guardedSessionIDs, fallbackID)
		}
		guardedSessionIDs = append(guardedSessionIDs, aliasIDs...)
		return bindingProvider, primaryKeys, primaryKeySessionIDs, aliasCandidates, guardedSessionIDs
	}
	tryBindIfUnchangedWithEpoch := func(authID string, crossAccount bool, minEpoch uint64, replaceableAuthIDs map[string]struct{}, agProviders map[string]struct{}, preferExactModel bool) (bool, concurrentExplicitBinding, bool, uint64) {
		bindingProvider, primaryKeys, primaryKeySessionIDs, aliasCandidates, guardedSessionIDs := explicitBindParams(authID)
		lookupFallbackID, lookupFallbackKey := "", ""
		if fallbackKey != "" && !isSubagent && !isFork {
			lookupFallbackID = fallbackID
			lookupFallbackKey = fallbackKey
		}
		return s.cache.setSessionAliasesPreserveForeignOwnersIfUnchangedWithEpoch(
			authID, bindingProvider, canonicalID, canonicalCacheKey, crossAccount,
			primaryKeys, primaryKeySessionIDs, aliasCandidates, minEpoch, guardedSessionIDs,
			replaceableAuthIDs, primaryID, cacheKey, lookupFallbackID, lookupFallbackKey, aliasIDs, aliasKeys, agProviders, preferExactModel, callerScope,
		)
	}
	tryBindIfUnchanged := func(authID string, crossAccount bool, replaceableAuthIDs map[string]struct{}, agProviders map[string]struct{}, preferExactModel bool) (bool, concurrentExplicitBinding, bool) {
		bound, existing, concurrent, _ := tryBindIfUnchangedWithEpoch(authID, crossAccount, startEpoch, replaceableAuthIDs, agProviders, preferExactModel)
		return bound, existing, concurrent
	}
	peekConcurrentExplicit := func(replaceableAuthIDs map[string]struct{}, agProviders map[string]struct{}, preferExactModel bool) (concurrentExplicitBinding, bool) {
		lookupFallbackID, lookupFallbackKey := "", ""
		if fallbackKey != "" && !isSubagent && !isFork {
			lookupFallbackID = fallbackID
			lookupFallbackKey = fallbackKey
		}
		return s.cache.peekConcurrentExplicitBinding(
			replaceableAuthIDs, primaryID, cacheKey, lookupFallbackID, lookupFallbackKey, aliasIDs, aliasKeys, agProviders, preferExactModel, callerScope,
		)
	}
	bindAdoptedPreserveOtherLive := func(authID string, crossAccount bool, replaceableAuthIDs map[string]struct{}, agProviders map[string]struct{}, preferExactModel bool) {
		bindingProvider, primaryKeys, primaryKeySessionIDs, aliasCandidates, guardedSessionIDs := explicitBindParams(authID)
		s.cache.setSessionAliasesAdoptedPreserveOtherLiveBindings(
			authID, bindingProvider, canonicalID, canonicalCacheKey, crossAccount,
			primaryKeys, primaryKeySessionIDs, aliasCandidates, startEpoch, guardedSessionIDs,
			replaceableAuthIDs, agProviders, preferExactModel, callerScope,
		)
	}

	if isKeepalive {
		return s.pickAntigravityKeepaliveReadOnly(ctx, provider, model, opts, availabilityCandidates, available, err, primaryID, fallbackID, aliasIDs, cacheKey, fallbackKey, aliasKeys, isSubagent, now, entry)
	}

	agProviders, isAG := antigravityAffinityProviders(provider, availabilityCandidates)
	preferExactModel := s.hasPerModelRebindNever()
	commitAdvisorBinding := func(
		proposed *Auth,
		expectedAuthID string,
		computeCrossAccount func(selectedAuth *Auth, prevAuthID string, prevXA bool) bool,
		baseXA bool,
		logBound func(boundAuth *Auth),
		reportOutcome func(result string, selectionID string),
	) (*Auth, error) {
		maxConcurrentBindAttempts := 4 + len(aliasIDs)
		auth := proposed
		prevAuthID := expectedAuthID
		prevXA := baseXA
		replaceableAuthIDs := make(map[string]struct{}, 2)
		if expectedAuthID != "" {
			replaceableAuthIDs[expectedAuthID] = struct{}{}
		}
		for attempt := 0; attempt < maxConcurrentBindAttempts; attempt++ {
			crossAccount := computeCrossAccount(auth, prevAuthID, prevXA)
			bound, existing, concurrent := tryBindIfUnchanged(auth.ID, crossAccount, replaceableAuthIDs, agProviders, preferExactModel)
			if !concurrent {
				if opts.Metadata != nil && crossAccount {
					opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
				}
				logBound(auth)
				outcome := pluginapi.SessionBindingOutcomeUnbound
				if bound {
					outcome = pluginapi.SessionBindingOutcomeApplied
				}
				emitSessionBindingOutcome(reportOutcome, opts, outcome, canPropagateSelectionID)
				return auth, nil
			}
			releaseAffinityReservation(&reservation)
			existingXA := existing.crossAccount
			existingAliasOnly := false
			adopted := adoptCanonicalSessionID(existing.sessionID, existing.aliases)
			if existing.fromAlias {
				if isAliasAffinityOnlyMatch(adopted, existing.sessionID, canonicalID) {
					existingAliasOnly = true
					aliasAffinityOnly = true
					existingXA = s.ownSessionCrossAccountHistory(canonicalID, aliasIDs, existing.authID, provider, availabilityCandidates, agProviders, callerScope)
				}
			} else if slices.Contains(existing.aliases, canonicalID) && isAliasAffinityOnlyMatch(adopted, existing.sessionID, canonicalID) {
				existingXA = s.ownSessionCrossAccountHistory(canonicalID, aliasIDs, existing.authID, provider, availabilityCandidates, agProviders, callerScope)
			}
			if existingAuth := pickSchedulerAuthByID(available, existing.authID); existingAuth != nil {
				if existingXA && opts.Metadata != nil {
					opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
				}
				bindAdoptedPreserveOtherLive(existingAuth.ID, existingXA, replaceableAuthIDs, agProviders, preferExactModel)
				entry.Infof("session-affinity: adopted concurrent binding after advisor | session=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), existingAuth.ID, provider, model)
				picked, errReserve := s.pickWithAffinityReservation(ctx, provider, model, opts, available, existingAuth, &reservation)
				emitSessionBindingOutcome(reportOutcome, opts, pluginapi.SessionBindingOutcomeSuperseded, canPropagateSelectionID && errReserve == nil && picked != nil)
				return picked, errReserve
			}
			if s.rebindNeverForModel(model) || (isAG && existingXA && !existingAliasOnly && isAntigravityBindingProvider(existing.provider)) {
				errBound := s.unavailableBoundAuthError(ctx, availabilityCandidates, model, opts, existing.authID, s.now())
				entry.Infof("session-affinity: concurrent binding auth unavailable, refusing failover | session=%s bound_auth=%s code=%s provider=%s model=%s", truncateSessionID(primaryID), existing.authID, errBound.Code, provider, model)
				emitSessionBindingOutcome(reportOutcome, opts, pluginapi.SessionBindingOutcomeSuperseded, false)
				return nil, errBound
			}
			if s.shouldPreserveBindingWhenUnavailable(ctx, availabilityCandidates, model, opts, existing.authID, s.now()) {
				failoverAuth, errFailover := s.pickWithAffinityReservation(ctx, provider, model, opts, fallbackAuths, nil, &reservation)
				if errFailover != nil || failoverAuth == nil {
					emitSessionBindingOutcome(reportOutcome, opts, pluginapi.SessionBindingOutcomeSuperseded, false)
					return failoverAuth, errFailover
				}
				failoverXA := existingXA || failoverAuth.ID != existing.authID
				if opts.Metadata != nil && failoverXA {
					opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
				}
				entry.Infof("session-affinity: concurrent binding auth transiently unavailable, failover without rebinding | session=%s bound_auth=%s failover_auth=%s provider=%s model=%s", truncateSessionID(primaryID), existing.authID, failoverAuth.ID, provider, model)
				emitSessionBindingOutcome(reportOutcome, opts, pluginapi.SessionBindingOutcomeSuperseded, canPropagateSelectionID)
				return failoverAuth, nil
			}
			replaceableAuthIDs[existing.authID] = struct{}{}
			prevAuthID = existing.authID
			prevXA = prevXA || existingXA
			var errReserve error
			auth, errReserve = s.pickWithAffinityReservation(ctx, provider, model, opts, available, auth, &reservation)
			if errReserve != nil || auth == nil {
				emitSessionBindingOutcome(reportOutcome, opts, pluginapi.SessionBindingOutcomeUnbound, false)
				return auth, errReserve
			}
		}
		crossAccount := computeCrossAccount(auth, prevAuthID, prevXA)
		if opts.Metadata != nil && crossAccount {
			opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
		}
		entry.Infof("session-affinity: concurrent binding contention exhausted retries, using selected auth without overwriting cache | session=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), auth.ID, provider, model)
		emitSessionBindingOutcome(reportOutcome, opts, pluginapi.SessionBindingOutcomeUnbound, canPropagateSelectionID)
		return auth, nil
	}
	matchedSessionID, matchedAliases, cachedAuthID, cachedProvider, cachedCrossAccount, cacheHit := s.explicitAffinityBinding(primaryID, cacheKey, callerScope, agProviders, true, preferExactModel)
	if cacheHit {
		adopted := adoptCanonicalSessionID(matchedSessionID, matchedAliases)
		if slices.Contains(matchedAliases, canonicalID) && isAliasAffinityOnlyMatch(adopted, matchedSessionID, canonicalID) {
			cachedCrossAccount = s.ownSessionCrossAccountHistory(canonicalID, aliasIDs, cachedAuthID, provider, availabilityCandidates, agProviders, callerScope)
		}
	}
	if !cacheHit {
		for idx, aliasKey := range aliasKeys {
			if aliasSessionID, aliasBindingAliases, aliasAuthID, aliasProvider, aliasXA, okAlias := s.explicitAffinityBinding(aliasIDs[idx], aliasKey, callerScope, agProviders, true, preferExactModel); okAlias {
				cachedAuthID, cachedProvider, cachedCrossAccount, cacheHit = aliasAuthID, aliasProvider, aliasXA, true
				adopted := adoptCanonicalSessionID(aliasSessionID, aliasBindingAliases)
				if isAliasAffinityOnlyMatch(adopted, aliasSessionID, canonicalID) {
					aliasAffinityOnly = true
					cachedCrossAccount = s.ownSessionCrossAccountHistory(canonicalID, aliasIDs, cachedAuthID, provider, availabilityCandidates, agProviders, callerScope)
				}
				break
			}
		}
	}
	if cacheHit {
		for _, auth := range available {
			if auth.ID == cachedAuthID {
				if cachedCrossAccount && opts.Metadata != nil {
					opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
				}
				bind(auth.ID, true, cachedCrossAccount)
				entry.Infof("session-affinity: cache hit | session=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), auth.ID, provider, model)
				return s.pickWithAffinityReservation(ctx, provider, model, opts, available, auth, &reservation)
			}
		}
		if s.rebindNeverForModel(model) || (isAG && cachedCrossAccount && !aliasAffinityOnly && isAntigravityBindingProvider(cachedProvider)) {
			bind(cachedAuthID, false, cachedCrossAccount, cachedProvider)
			errBound := s.unavailableBoundAuthError(ctx, availabilityCandidates, model, opts, cachedAuthID, now)
			entry.Infof("session-affinity: cache hit but bound auth unavailable, refusing failover | session=%s bound_auth=%s code=%s provider=%s model=%s", truncateSessionID(primaryID), cachedAuthID, errBound.Code, provider, model)
			return nil, errBound
		}
		if err != nil {
			return nil, err
		}
		preserveBinding := s.shouldPreserveBindingWhenUnavailable(ctx, availabilityCandidates, model, opts, cachedAuthID, now)
		var (
			auth          *Auth
			calledAdvisor bool
			reportOutcome func(result string, selectionID string)
		)
		if preserveBinding {
			// Transient failover keeps the existing binding; skip binding-preference advisors.
			auth, err = s.pickWithAffinityReservation(ctx, provider, model, opts, fallbackAuths, nil, &reservation)
		} else {
			// Cached auth not available and binding is being replaced.
			auth, calledAdvisor, reportOutcome, err = s.pickNewOrReplacedBinding(ctx, provider, model, opts, available, fallbackAuths, &reservation)
		}
		if err != nil {
			return nil, err
		}
		if auth == nil {
			return nil, nil
		}
		if preserveBinding {
			crossAccount := cachedCrossAccount || auth.ID != cachedAuthID
			if opts.Metadata != nil && crossAccount {
				opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
			}
			// The binding stays on its credential, so this request's switch is not recorded in it.
			bind(cachedAuthID, false, cachedCrossAccount, cachedProvider)
			entry.Infof("session-affinity: cache hit but auth transiently unavailable, failover without rebinding | session=%s bound_auth=%s failover_auth=%s provider=%s model=%s", truncateSessionID(primaryID), cachedAuthID, auth.ID, provider, model)
			return auth, nil
		}
		if calledAdvisor {
			return commitAdvisorBinding(
				auth,
				cachedAuthID,
				func(selectedAuth *Auth, prevAuthID string, prevXA bool) bool {
					return prevXA || selectedAuth.ID != prevAuthID
				},
				cachedCrossAccount,
				func(boundAuth *Auth) {
					entry.Infof("session-affinity: cache hit but auth unavailable, reselected | session=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), boundAuth.ID, provider, model)
				},
				reportOutcome,
			)
		}
		crossAccount := cachedCrossAccount || auth.ID != cachedAuthID
		if opts.Metadata != nil && crossAccount {
			opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
		}
		bind(auth.ID, true, crossAccount)
		entry.Infof("session-affinity: cache hit but auth unavailable, reselected | session=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), auth.ID, provider, model)
		return auth, nil
	}

	mergeReleasedCrossAccount := func(selectedAuth *Auth, baseCrossAccount bool) bool {
		if baseCrossAccount || s.cache == nil || selectedAuth == nil {
			return baseCrossAccount
		}
		historyProviders := make([]string, 0, 3)
		if authProv := canonicalSchedulingProvider(executorKeyFromAuth(selectedAuth)); authProv != "" {
			historyProviders = append(historyProviders, authProv)
		}
		if reqProv := canonicalSchedulingProvider(provider); reqProv != "" {
			historyProviders = append(historyProviders, reqProv)
		}
		if isAG {
			for agProv := range agProviders {
				historyProviders = append(historyProviders, agProv)
			}
		}
		historySessionIDs := make([]string, 0, 2+len(aliasIDs))
		historySessionIDs = append(historySessionIDs, canonicalID)
		if primaryID != canonicalID {
			historySessionIDs = append(historySessionIDs, primaryID)
		}
		for _, aliasID := range aliasIDs {
			if cliproxysession.IsVerifiedAntigravityFNVAlias(canonicalID, aliasID) ||
				cliproxysession.IsVerifiedAntigravityFNVAlias(aliasID, canonicalID) {
				historySessionIDs = append(historySessionIDs, aliasID)
			}
		}
		prevAuthID, prevXA, hasReleased := s.cache.releasedSessionHistory(historyProviders, historySessionIDs, callerScope)
		if !hasReleased {
			return baseCrossAccount
		}
		return prevXA || (prevAuthID != "" && selectedAuth.ID != prevAuthID)
	}

	var failedOverFromAuthID string
	var inheritedCrossAccount bool
	if isSubagent && s.subagentAffinity && isGuardianRequest(opts.Headers) {
		providers := make(map[string]struct{})
		schedulingProvider := canonicalSchedulingProvider(provider)
		for _, candidate := range available {
			candidateProvider := canonicalSchedulingProvider(executorKeyFromAuth(candidate))
			if candidateProvider == "" {
				candidateProvider = schedulingProvider
			}
			if schedulingProvider == "mixed" || candidateProvider == schedulingProvider {
				providers[candidateProvider] = struct{}{}
			}
		}
		if parentAuthID, parentXA := s.cache.latestSessionAuthWithState(fallbackID, providers, callerScope); parentAuthID != "" {
			for _, auth := range available {
				if auth.ID == parentAuthID {
					crossAccount := mergeReleasedCrossAccount(auth, parentXA)
					if crossAccount && opts.Metadata != nil {
						opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
					}
					bind(auth.ID, true, crossAccount)
					entry.Infof("session-affinity: guardian inherited parent binding | session=%s parent=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), truncateSessionID(fallbackID), auth.ID, provider, model)
					return s.pickWithAffinityReservation(ctx, provider, model, opts, available, auth, &reservation)
				}
			}
			failedOverFromAuthID = parentAuthID
			if parentXA {
				inheritedCrossAccount = true
			}
		}
	}

	if fallbackKey != "" {
		var (
			cachedAuthID         string
			fallbackProvider     string
			fallbackXA           bool
			fallbackAffinityOnly bool
			fallbackHit          bool
		)
		if preferExactModel {
			cachedAuthID, fallbackProvider, fallbackXA, fallbackAffinityOnly, fallbackHit = s.cache.getWithAffinityOnly(fallbackKey, fallbackID)
		}
		if !fallbackHit {
			_, _, cachedAuthID, fallbackProvider, fallbackXA, fallbackHit = s.cache.latestSessionBindingWithProvider(fallbackID, agProviders, callerScope)
		}
		if !fallbackHit && !preferExactModel {
			cachedAuthID, fallbackProvider, fallbackXA, fallbackAffinityOnly, fallbackHit = s.cache.getWithAffinityOnly(fallbackKey, fallbackID)
		}
		if fallbackHit && isSubagent && s.subagentAffinity && fallbackAffinityOnly {
			fallbackXA = s.ownSessionCrossAccountHistory(fallbackID, nil, cachedAuthID, provider, availabilityCandidates, agProviders, callerScope)
		}
		if !fallbackHit && isAG && isSubagent && s.subagentAffinity {
			cachedAuthID = s.cache.latestParentAffinityAuth(fallbackID, agProviders, callerScope)
			fallbackHit = cachedAuthID != ""
		}
		if fallbackHit {
			for _, auth := range available {
				if auth.ID == cachedAuthID {
					if !isSubagent || s.subagentAffinity {
						crossAccount := mergeReleasedCrossAccount(auth, fallbackXA)
						if crossAccount && opts.Metadata != nil {
							opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
						}
						bind(auth.ID, true, crossAccount)
						if isFork {
							entry.Infof("session-affinity: fork cache hit | session=%s parent=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), truncateSessionID(fallbackID), auth.ID, provider, model)
						} else {
							entry.Infof("session-affinity: fallback cache hit | session=%s fallback=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), truncateSessionID(fallbackID), auth.ID, provider, model)
						}
						return s.pickWithAffinityReservation(ctx, provider, model, opts, available, auth, &reservation)
					}
				}
			}
			if !isSubagent && !isFork && (s.rebindNeverForModel(model) || (isAG && fallbackXA && !fallbackAffinityOnly && isAntigravityBindingProvider(fallbackProvider))) {
				bind(cachedAuthID, false, fallbackXA, fallbackProvider)
				errBound := s.unavailableBoundAuthError(ctx, availabilityCandidates, model, opts, cachedAuthID, now)
				entry.Infof("session-affinity: fallback cache hit but bound auth unavailable, refusing failover | session=%s fallback=%s bound_auth=%s code=%s provider=%s model=%s", truncateSessionID(primaryID), truncateSessionID(fallbackID), cachedAuthID, errBound.Code, provider, model)
				return nil, errBound
			}
			if !isSubagent && !isFork && s.shouldPreserveBindingWhenUnavailable(ctx, availabilityCandidates, model, opts, cachedAuthID, now) {
				auth, err := s.pickWithAffinityReservation(ctx, provider, model, opts, fallbackAuths, nil, &reservation)
				if err != nil {
					return nil, err
				}
				if auth == nil {
					return nil, nil
				}
				crossAccount := fallbackXA || auth.ID != cachedAuthID
				if opts.Metadata != nil && crossAccount {
					opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
				}
				// The binding stays on its credential, so this request's switch is not recorded in it.
				bind(cachedAuthID, false, fallbackXA, fallbackProvider)
				entry.Infof("session-affinity: fallback cache hit but auth transiently unavailable, failover without rebinding | session=%s fallback=%s bound_auth=%s failover_auth=%s provider=%s model=%s", truncateSessionID(primaryID), truncateSessionID(fallbackID), cachedAuthID, auth.ID, provider, model)
				return auth, nil
			}
			if (!isSubagent || s.subagentAffinity) && cachedAuthID != "" {
				failedOverFromAuthID = cachedAuthID
				if fallbackXA {
					inheritedCrossAccount = true
				}
			}
		}
	}

	if err != nil {
		return nil, err
	}
	adoptOrHandleConcurrent := func(existing concurrentExplicitBinding, nowCheck time.Time) (*Auth, bool, error) {
		existingXA := existing.crossAccount
		existingAliasOnly := false
		adopted := adoptCanonicalSessionID(existing.sessionID, existing.aliases)
		if existing.fromAlias {
			if isAliasAffinityOnlyMatch(adopted, existing.sessionID, canonicalID) {
				existingAliasOnly = true
				aliasAffinityOnly = true
				existingXA = s.ownSessionCrossAccountHistory(canonicalID, aliasIDs, existing.authID, provider, availabilityCandidates, agProviders, callerScope)
			}
		} else if slices.Contains(existing.aliases, canonicalID) && isAliasAffinityOnlyMatch(adopted, existing.sessionID, canonicalID) {
			existingXA = s.ownSessionCrossAccountHistory(canonicalID, aliasIDs, existing.authID, provider, availabilityCandidates, agProviders, callerScope)
		}
		if existingAuth := pickSchedulerAuthByID(available, existing.authID); existingAuth != nil {
			if existingXA && opts.Metadata != nil {
				opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
			}
			bindAdoptedPreserveOtherLive(existingAuth.ID, existingXA, nil, agProviders, preferExactModel)
			entry.Infof("session-affinity: adopted concurrent binding after restore lookup | session=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), existingAuth.ID, provider, model)
			picked, errAdopt := s.pickWithAffinityReservation(ctx, provider, model, opts, available, existingAuth, &reservation)
			return picked, true, errAdopt
		}
		if s.rebindNeverForModel(model) || (isAG && existingXA && !existingAliasOnly && isAntigravityBindingProvider(existing.provider)) {
			errBound := s.unavailableBoundAuthError(ctx, availabilityCandidates, model, opts, existing.authID, nowCheck)
			entry.Infof("session-affinity: concurrent binding auth unavailable after restore lookup, refusing failover | session=%s bound_auth=%s code=%s provider=%s model=%s", truncateSessionID(primaryID), existing.authID, errBound.Code, provider, model)
			return nil, true, errBound
		}
		if s.shouldPreserveBindingWhenUnavailable(ctx, availabilityCandidates, model, opts, existing.authID, nowCheck) {
			failoverAuth, errFailover := s.pickWithAffinityReservation(ctx, provider, model, opts, fallbackAuths, nil, &reservation)
			if errFailover != nil || failoverAuth == nil {
				return failoverAuth, true, errFailover
			}
			failoverXA := existingXA || failoverAuth.ID != existing.authID
			if opts.Metadata != nil && failoverXA {
				opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
			}
			entry.Infof("session-affinity: concurrent binding auth transiently unavailable after restore lookup, failover without rebinding | session=%s bound_auth=%s failover_auth=%s provider=%s model=%s", truncateSessionID(primaryID), existing.authID, failoverAuth.ID, provider, model)
			return failoverAuth, true, nil
		}
		failedOverFromAuthID = existing.authID
		if existingXA {
			inheritedCrossAccount = true
		}
		return nil, false, nil
	}

	liveEval := sessionBindingRestoreLiveEvaluatorFromContext(ctx)
	refreshCandidatesAfterLookup := func(checkNow time.Time) error {
		if liveEval == nil || liveEval.refreshCandidates == nil {
			return nil
		}
		freshAvailable, freshAvailability, freshTransient, errRefresh := liveEval.refreshCandidates(checkNow)
		if _, weighted := s.fallback.(*WeightedRoundRobinSelector); weighted {
			freshAvailability = positiveWeightAuths(freshAvailability)
			freshAvailable = positiveWeightAuths(freshAvailable)
		}
		availabilityCandidates = freshAvailability
		auths = freshAvailability
		agProviders, isAG = antigravityAffinityProviders(provider, availabilityCandidates)
		if ctx != nil {
			ctx = context.WithValue(ctx, sessionAffinityTransientAuthIDsKey{}, freshTransient)
		}
		if errRefresh != nil {
			available = nil
			fallbackAuths = nil
			return errRefresh
		}
		available = freshAvailable
		fallbackAuths = highestPriorityAuths(available)
		return nil
	}

	attemptedRestoreLookup := false
	if isExplicitSession && failedOverFromAuthID == "" && len(available) > 0 && pinnedAuthIDFromMetadata(opts.Metadata) == "" && s.cache != nil {
		if restorer := sessionBindingRestorerFromContext(ctx); restorer != nil {
			ttl := s.cache.TTL()
			hostStart := s.hostStartedAt()
			schedulingProv := canonicalSchedulingProvider(provider)
			_, _, _, _, guardedRestoreSessionIDs := explicitBindParams("")
			if ttl > 0 && !hostStart.IsZero() && now.Sub(hostStart) < ttl && !s.cache.isReleasedAfterForModel("", guardedRestoreSessionIDs, 0, modelKey, schedulingProv, callerScope) {
				bindingKey := ExplicitSessionBindingKey(callerScope, provider, modelKey, canonicalID)
				sessionKey := ExplicitSessionKey(canonicalID)
				if bindingKey != "" && sessionKey != "" {
					attemptedRestoreLookup = true
					lookupAliasKeys := verifiedAliasSessionKeys(canonicalID, aliasIDs)
					lookupReq := pluginapi.SessionBindingRestoreLookupRequest{
						BindingKey:       bindingKey,
						SessionKey:       sessionKey,
						AliasSessionKeys: lookupAliasKeys,
						Provider:         schedulingProv,
						Model:            modelKey,
						AffinityTTL:      ttl,
						HostStartedAt:    hostStart,
						Now:              now,
						Candidates:       sessionBindingAdvisorCandidates(available),
					}
					resp, handledRestore, confirmRestore, errLookup := restorer.LookupSessionBindingRestore(detachAdvisorCallbackContext(ctx), lookupReq)
					if errCtx := ctx.Err(); errCtx != nil {
						return nil, errCtx
					}
					// Refresh candidate snapshot immediately after the external lookup returns so
					// both restore reservation and fallback operate on live credential snapshots
					// (fresh weights, providers, cooldowns, and disabled state).
					nowAfter := s.now()
					errRefresh := refreshCandidatesAfterLookup(nowAfter)
					selectorCurrent := func() bool {
						return liveEval == nil || liveEval.isSelectorCurrent == nil || liveEval.isSelectorCurrent()
					}
					if errLookup == nil && errRefresh == nil && handledRestore && resp.Handled && selectorCurrent() {
						expiryOK := !resp.LastActiveAt.IsZero() &&
							!resp.LastActiveAt.After(hostStart) &&
							!resp.LastActiveAt.After(nowAfter) &&
							nowAfter.Sub(resp.LastActiveAt) < ttl &&
							(resp.ExpiresAt.IsZero() || nowAfter.Before(resp.ExpiresAt))
						restoredAuth := pickSchedulerAuthByID(available, strings.TrimSpace(resp.AuthID))
						eligibleAfter := expiryOK && restoredAuth != nil
						if eligibleAfter && (liveEval == nil || liveEval.refreshCandidates == nil) {
							blocked, _, _ := isAuthBlockedForModelForRequest(ctx, restoredAuth, model, nowAfter, opts.Headers)
							eligibleAfter = !isAuthDisabled(restoredAuth) && !blocked
						}
						if eligibleAfter {
							picked, errReserve := s.pickWithAffinityReservation(ctx, provider, model, opts, available, restoredAuth, &reservation)
							if errCtx := ctx.Err(); errCtx != nil {
								releaseAffinityReservation(&reservation)
								return nil, errCtx
							}
							if errReserve == nil && picked != nil && selectorCurrent() {
								crossAccount := mergeReleasedCrossAccount(picked, inheritedCrossAccount || resp.CrossAccount)
								bound, existing, concurrent, commitEpoch := tryBindIfUnchangedWithEpoch(picked.ID, crossAccount, 0, nil, agProviders, preferExactModel)
								if !concurrent {
									if bound {
										if crossAccount {
											if opts.Metadata != nil {
												opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
											}
											markSessionIDs := make([]string, 0, 1+len(aliasIDs))
											markSessionIDs = append(markSessionIDs, canonicalID)
											for _, aliasID := range aliasIDs {
												if cliproxysession.IsVerifiedAntigravityFNVAlias(canonicalID, aliasID) ||
													cliproxysession.IsVerifiedAntigravityFNVAlias(aliasID, canonicalID) {
													markSessionIDs = append(markSessionIDs, aliasID)
												}
											}
											s.cache.MarkSessionCrossAccountForScopeAndAuth(callerScope, picked.ID, markSessionIDs...)
										}
										cacheRef := s.cache
										restoreStillValid := func() bool {
											if !selectorCurrent() {
												return false
											}
											return cacheRef == nil || !cacheRef.isReleasedAfterForModel(picked.ID, guardedRestoreSessionIDs, commitEpoch, modelKey, schedulingProv, callerScope)
										}
										emitSessionBindingRestoreConfirm(confirmRestore, nowAfter, nowAfter.Add(ttl), crossAccount, restoreStillValid)
										entry.Infof("session-affinity: restored explicit binding from plugin | session=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), picked.ID, provider, model)
										return picked, nil
									}
									// Explicit release occurred since startup or during lookup; never resurrect.
									releaseAffinityReservation(&reservation)
								} else {
									// A live concurrent binding wins over a late restore lookup.
									releaseAffinityReservation(&reservation)
									adoptedAuth, resolved, errAdopted := adoptOrHandleConcurrent(existing, nowAfter)
									if resolved {
										return adoptedAuth, errAdopted
									}
								}
							} else {
								releaseAffinityReservation(&reservation)
							}
						}
					}
					// Lookup did not restore: adopt any concurrent live binding before running
					// fallback or advisor selection on the refreshed candidate snapshot.
					if existing, hasConcurrent := peekConcurrentExplicit(nil, agProviders, preferExactModel); hasConcurrent {
						adoptedAuth, resolved, errAdopted := adoptOrHandleConcurrent(existing, nowAfter)
						if resolved {
							return adoptedAuth, errAdopted
						}
					}
					if errRefresh != nil {
						return nil, errRefresh
					}
				}
			}
		}
	}
	auth, calledAdvisor, reportOutcome, err := s.pickNewOrReplacedBinding(ctx, provider, model, opts, available, fallbackAuths, &reservation)
	if err != nil {
		return nil, err
	}
	if auth == nil {
		return nil, nil
	}
	if calledAdvisor || attemptedRestoreLookup {
		return commitAdvisorBinding(
			auth,
			failedOverFromAuthID,
			func(selectedAuth *Auth, prevAuthID string, prevXA bool) bool {
				fromAuthID := failedOverFromAuthID
				if prevAuthID != "" {
					fromAuthID = prevAuthID
				}
				return mergeReleasedCrossAccount(selectedAuth, prevXA || (fromAuthID != "" && selectedAuth.ID != fromAuthID))
			},
			inheritedCrossAccount,
			func(boundAuth *Auth) {
				if isFork && fallbackID != "" {
					entry.Infof("session-affinity: fork bound to new auth | session=%s parent=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), truncateSessionID(fallbackID), boundAuth.ID, provider, model)
				} else {
					entry.Infof("session-affinity: cache miss, new binding | session=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), boundAuth.ID, provider, model)
				}
			},
			reportOutcome,
		)
	}
	crossAccount := mergeReleasedCrossAccount(auth, inheritedCrossAccount || (failedOverFromAuthID != "" && auth.ID != failedOverFromAuthID))
	if opts.Metadata != nil && crossAccount {
		opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
	}
	bind(auth.ID, true, crossAccount)
	if isFork && fallbackID != "" {
		entry.Infof("session-affinity: fork bound to new auth | session=%s parent=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), truncateSessionID(fallbackID), auth.ID, provider, model)
	} else {
		entry.Infof("session-affinity: cache miss, new binding | session=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), auth.ID, provider, model)
	}
	return auth, nil
}

func releaseAffinityReservation(reservation **weightedReservation) {
	if reservation == nil || *reservation == nil {
		return
	}
	(*reservation).finish(false)
	*reservation = nil
}

type advisorDetachedContext struct {
	parent context.Context
}

func (c advisorDetachedContext) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c advisorDetachedContext) Done() <-chan struct{}       { return c.parent.Done() }
func (c advisorDetachedContext) Err() error                  { return c.parent.Err() }
func (c advisorDetachedContext) Value(any) any               { return nil }

func detachAdvisorCallbackContext(parent context.Context) context.Context {
	if parent == nil {
		return context.Background()
	}
	return advisorDetachedContext{parent: parent}
}

func emitSessionBindingOutcome(report func(result string, selectionID string), opts cliproxyexecutor.Options, result string, hasSelectedAuth bool) {
	if report == nil {
		return
	}
	selectionID := ""
	if hasSelectedAuth && opts.Metadata != nil {
		selectionID = uuid.NewString()
		opts.Metadata[cliproxyexecutor.SelectionIDMetadataKey] = selectionID
	} else {
		clearSchedulerSelectionID(opts.Metadata)
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			log.WithField("result", result).Errorf("session binding outcome reporter panic recovered: %v", recovered)
		}
	}()
	report(result, selectionID)
}

func (s *SessionAffinitySelector) pickNewOrReplacedBinding(
	ctx context.Context,
	provider string,
	model string,
	opts cliproxyexecutor.Options,
	available []*Auth,
	fallbackAuths []*Auth,
	reservation **weightedReservation,
) (*Auth, bool, func(result string, selectionID string), error) {
	if ctx != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return nil, false, nil, errCtx
		}
	}
	advised, calledAdvisor, reportOutcome, errAdvise := s.adviseBindingCandidate(ctx, opts, available)
	if errAdvise != nil {
		return nil, calledAdvisor, nil, errAdvise
	}
	if advised != nil {
		picked, errPick := s.pickWithAffinityReservation(ctx, provider, model, opts, available, advised, reservation)
		if errPick != nil || picked == nil {
			emitSessionBindingOutcome(reportOutcome, opts, pluginapi.SessionBindingOutcomeUnbound, false)
			return picked, calledAdvisor, nil, errPick
		}
		return picked, calledAdvisor, reportOutcome, nil
	}
	picked, errPick := s.pickWithAffinityReservation(ctx, provider, model, opts, fallbackAuths, nil, reservation)
	return picked, calledAdvisor, nil, errPick
}

func (s *SessionAffinitySelector) adviseBindingCandidate(
	ctx context.Context,
	opts cliproxyexecutor.Options,
	available []*Auth,
) (*Auth, bool, func(result string, selectionID string), error) {
	advisor := sessionBindingAdvisorFromContext(ctx)
	if advisor == nil || len(available) <= 1 || pinnedAuthIDFromMetadata(opts.Metadata) != "" {
		return nil, false, nil, nil
	}
	if ctx != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return nil, false, nil, errCtx
		}
	}
	candidates := sessionBindingAdvisorCandidates(available)
	if len(candidates) <= 1 {
		return nil, false, nil, nil
	}
	req := pluginapi.SchedulerPickRequest{
		Candidates: candidates,
	}
	advisorCtx := detachAdvisorCallbackContext(ctx)

	var (
		resp          pluginapi.SchedulerPickResponse
		handled       bool
		reportOutcome func(result string, selectionID string)
		errAdvise     error
	)
	if outcomeAdvisor, okOutcome := advisor.(PluginSessionBindingOutcomeAdvisor); okOutcome {
		resp, handled, reportOutcome, errAdvise = outcomeAdvisor.AdviseSessionBindingWithOutcome(advisorCtx, req)
	} else {
		resp, handled, errAdvise = advisor.AdviseSessionBinding(advisorCtx, req)
	}
	if ctx != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return nil, true, nil, errCtx
		}
	}
	if errAdvise != nil || !handled || !resp.Handled || resp.Reject || strings.TrimSpace(resp.DelegateBuiltin) != "" {
		return nil, true, nil, nil
	}
	authID := strings.TrimSpace(resp.AuthID)
	if authID == "" {
		return nil, true, nil, nil
	}
	advised := pickSchedulerAuthByID(available, authID)
	if advised == nil {
		return nil, true, nil, nil
	}
	return advised, true, reportOutcome, nil
}

func sessionBindingAdvisorCandidates(auths []*Auth) []pluginapi.SchedulerAuthCandidate {
	if len(auths) == 0 {
		return nil
	}
	out := make([]pluginapi.SchedulerAuthCandidate, 0, len(auths))
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		id := strings.TrimSpace(auth.ID)
		if id == "" {
			continue
		}
		provider := strings.ToLower(strings.TrimSpace(auth.Provider))
		if provider == "" {
			provider = strings.ToLower(strings.TrimSpace(executorKeyFromAuth(auth)))
		}
		out = append(out, pluginapi.SchedulerAuthCandidate{
			ID:       id,
			Provider: provider,
			Priority: authPriority(auth),
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

const (
	antigravityKeepaliveMetadataKey = "_antigravity_prompt_cache_keepalive"
	countTokensOperationMetadataKey = "_count_tokens_operation"
)

func setCountTokensOperationMetadata(opts *cliproxyexecutor.Options, isCountTokens bool) {
	if opts == nil {
		return
	}
	if isCountTokens {
		opts.EnsureMetadata()
		opts.Metadata[countTokensOperationMetadataKey] = true
		return
	}
	if opts.Metadata != nil {
		delete(opts.Metadata, countTokensOperationMetadataKey)
	}
}

func isCountTokensOperationMetadata(meta map[string]any) bool {
	if meta == nil {
		return false
	}
	marked, ok := meta[countTokensOperationMetadataKey].(bool)
	return ok && marked
}

func isCountTokensResult(res Result) bool {
	return res.SkipQuotaObservation || isCountTokensOperationMetadata(res.Options.Metadata)
}

func isAntigravityKeepaliveMarked(meta map[string]any) bool {
	if meta == nil {
		return false
	}
	marked, ok := meta[antigravityKeepaliveMetadataKey].(bool)
	return ok && marked
}

func unboundKeepaliveError() *Error {
	return &Error{
		Code:       "auth_not_found",
		Message:    "keepalive request has no active session binding",
		HTTPStatus: http.StatusNotFound,
	}
}

func isAntigravityPromptCacheKeepalive(provider string, auths []*Auth, opts cliproxyexecutor.Options) bool {
	if !cliproxysession.IsAntigravityPromptCacheKeepalivePayload(opts.OriginalRequest) {
		return false
	}
	if isAntigravityKeepaliveMarked(opts.Metadata) {
		return true
	}
	_, isAG := antigravityAffinityProviders(provider, auths)
	return isAG
}

func isAntigravityKeepaliveResult(res Result) bool {
	if isAntigravityKeepaliveMarked(res.Options.Metadata) {
		return true
	}
	if !cliproxysession.IsAntigravityPromptCacheKeepalivePayload(res.Options.OriginalRequest) {
		return false
	}
	if p := canonicalSchedulingProvider(res.Provider); p != "" && p != "mixed" {
		return p == "antigravity"
	}
	if res.Options.Metadata != nil {
		if raw, ok := res.Options.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey].(string); ok {
			return canonicalSchedulingProvider(raw) == "antigravity"
		}
	}
	return false
}

func isCrossAccountFailoverMetadata(meta map[string]any) bool {
	if meta == nil {
		return false
	}
	flag, ok := meta[cliproxyexecutor.CrossAccountFailoverMetadataKey].(bool)
	return ok && flag
}

func isAliasAffinityOnlyMatch(adopted bool, matchedSessionID, canonicalID string) bool {
	matchedSessionID = strings.TrimSpace(matchedSessionID)
	return !adopted && matchedSessionID != "" && matchedSessionID != canonicalID &&
		!cliproxysession.IsVerifiedAntigravityFNVAlias(canonicalID, matchedSessionID) &&
		!cliproxysession.IsVerifiedAntigravityFNVAlias(matchedSessionID, canonicalID)
}

func sessionAffinityCacheKey(provider, sessionID, model, callerScope string) string {
	provider = canonicalSchedulingProvider(provider)
	key := provider + "::" + sessionID + "::" + model
	if callerScope != "" {
		return callerScope + "\x00" + key
	}
	return key
}

// isAntigravityBindingProvider reports whether the Antigravity cross-account pin
// applies to a binding with the recorded provider. Explicit non-Antigravity
// bindings on a mixed route are not pinned; bindings without a concrete provider
// ("" or "mixed") consistently preserve the legacy pin behavior.
func isAntigravityBindingProvider(boundProvider string) bool {
	switch canonicalSchedulingProvider(boundProvider) {
	case "", "mixed", "antigravity":
		return true
	default:
		return false
	}
}

func (s *SessionAffinitySelector) explicitAffinityBinding(sessionID, key, callerScope string, agProviders map[string]struct{}, refresh bool, preferExactModel bool) (string, []string, string, string, bool, bool) {
	lookupExact := func() (string, []string, string, string, bool, bool) {
		if refresh {
			return s.cache.getAndRefreshWithBindingProvider(key)
		}
		return s.cache.peekWithBindingProvider(key)
	}
	if preferExactModel {
		if canonical, aliases, authID, boundProvider, crossAccount, ok := lookupExact(); ok {
			return canonical, aliases, authID, boundProvider, crossAccount, true
		}
	}
	if canonical, aliases, authID, boundProvider, crossAccount, ok := s.cache.latestSessionBindingWithProvider(sessionID, agProviders, callerScope); ok {
		return canonical, aliases, authID, boundProvider, crossAccount, true
	}
	if preferExactModel {
		return "", nil, "", "", false, false
	}
	return lookupExact()
}

func (s *SessionAffinitySelector) ownSessionCrossAccountHistory(
	canonicalID string,
	aliasIDs []string,
	pickedAuthID, provider string,
	auths []*Auth,
	agProviders map[string]struct{},
	callerScopes ...string,
) bool {
	if s == nil || s.cache == nil || canonicalID == "" {
		return false
	}
	var providers map[string]struct{}
	bindingProvider := canonicalSchedulingProvider(provider)
	if pickedAuthID != "" {
		for _, candidate := range auths {
			if candidate != nil && candidate.ID == pickedAuthID {
				if candidateProvider := canonicalSchedulingProvider(executorKeyFromAuth(candidate)); candidateProvider != "" {
					bindingProvider = candidateProvider
				}
				break
			}
		}
	}
	if bindingProvider != "" && bindingProvider != "mixed" {
		if _, ok := agProviders[bindingProvider]; ok && len(agProviders) == 1 {
			providers = agProviders
		} else {
			providers = map[string]struct{}{bindingProvider: {}}
		}
	} else if len(agProviders) > 0 {
		providers = agProviders
	}
	if len(providers) == 0 {
		return false
	}
	if _, _, ownAuthID, ownXA, okOwn := s.cache.latestSessionBindingWithState(canonicalID, providers, callerScopes...); okOwn {
		if ownXA || (pickedAuthID != "" && ownAuthID != "" && ownAuthID != pickedAuthID) {
			return true
		}
	}
	for _, aliasID := range aliasIDs {
		if aliasID == "" || aliasID == canonicalID {
			continue
		}
		if !cliproxysession.IsVerifiedAntigravityFNVAlias(canonicalID, aliasID) &&
			!cliproxysession.IsVerifiedAntigravityFNVAlias(aliasID, canonicalID) {
			continue
		}
		if _, _, ownAuthID, ownXA, okOwn := s.cache.latestSessionBindingWithState(aliasID, providers, callerScopes...); okOwn {
			if ownXA || (pickedAuthID != "" && ownAuthID != "" && ownAuthID != pickedAuthID) {
				return true
			}
		}
	}
	return false
}

func (s *SessionAffinitySelector) pickAntigravityKeepaliveReadOnly(
	ctx context.Context,
	provider, model string,
	opts cliproxyexecutor.Options,
	availabilityCandidates, available []*Auth,
	errAvailable error,
	primaryID, fallbackID string,
	aliasIDs []string,
	cacheKey, fallbackKey string,
	aliasKeys []string,
	isSubagent bool,
	now time.Time,
	entry *log.Entry,
) (*Auth, error) {
	canonicalID := primaryID
	adoptKeepaliveCanonical := func(matchedSessionID string) bool {
		matchedSessionID = strings.TrimSpace(matchedSessionID)
		if matchedSessionID == "" || matchedSessionID == canonicalID {
			return false
		}
		if !cliproxysession.IsVerifiedAntigravityFNVAlias(matchedSessionID, primaryID) {
			return false
		}
		canonicalID = matchedSessionID
		if opts.Metadata != nil {
			opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = canonicalID
		}
		return true
	}
	agProviders, isAG := antigravityAffinityProvidersForOptions(provider, availabilityCandidates, opts)
	callerScope := sessionMetadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	preferExactModel := s.hasPerModelRebindNever()
	matchedSessionID, matchedAliases, cachedAuthID, _, cachedCrossAccount, cacheHit := s.explicitAffinityBinding(primaryID, cacheKey, callerScope, agProviders, false, preferExactModel)
	if cacheHit {
		adopted := adoptKeepaliveCanonical(matchedSessionID)
		if slices.Contains(matchedAliases, canonicalID) && isAliasAffinityOnlyMatch(adopted, matchedSessionID, canonicalID) {
			cachedCrossAccount = s.ownSessionCrossAccountHistory(canonicalID, aliasIDs, cachedAuthID, provider, availabilityCandidates, agProviders, callerScope)
		}
	}
	if !cacheHit {
		for idx, aliasKey := range aliasKeys {
			if aliasSessionID, _, aliasAuthID, _, aliasXA, okAlias := s.explicitAffinityBinding(aliasIDs[idx], aliasKey, callerScope, agProviders, false, preferExactModel); okAlias {
				cachedAuthID, cachedCrossAccount, cacheHit = aliasAuthID, aliasXA, true
				adopted := adoptKeepaliveCanonical(aliasSessionID)
				if isAliasAffinityOnlyMatch(adopted, aliasSessionID, canonicalID) {
					cachedCrossAccount = s.ownSessionCrossAccountHistory(canonicalID, aliasIDs, cachedAuthID, provider, availabilityCandidates, agProviders, callerScope)
				}
				break
			}
		}
	}
	if !cacheHit && fallbackKey != "" && (!isSubagent || s.subagentAffinity) {
		var fallbackAffinityOnly bool
		if preferExactModel {
			cachedAuthID, cachedCrossAccount, fallbackAffinityOnly, cacheHit = s.cache.peekWithAffinityOnly(fallbackKey, fallbackID)
			if cacheHit && isSubagent && s.subagentAffinity && fallbackAffinityOnly {
				cachedCrossAccount = s.ownSessionCrossAccountHistory(fallbackID, nil, cachedAuthID, provider, availabilityCandidates, agProviders, callerScope)
			}
		}
		if !cacheHit {
			cachedAuthID, cachedCrossAccount = s.cache.latestSessionAuthWithState(fallbackID, agProviders, callerScope)
			cacheHit = cachedAuthID != ""
		}
		if !cacheHit && !preferExactModel {
			cachedAuthID, cachedCrossAccount, fallbackAffinityOnly, cacheHit = s.cache.peekWithAffinityOnly(fallbackKey, fallbackID)
			if cacheHit && isSubagent && s.subagentAffinity && fallbackAffinityOnly {
				cachedCrossAccount = s.ownSessionCrossAccountHistory(fallbackID, nil, cachedAuthID, provider, availabilityCandidates, agProviders, callerScope)
			}
		}
		if !cacheHit && isAG && isSubagent && s.subagentAffinity {
			cachedAuthID = s.cache.latestParentAffinityAuth(fallbackID, agProviders, callerScope)
			cacheHit = cachedAuthID != ""
		}
	}
	if !cacheHit {
		entry.Debugf("session-affinity: keepalive cache miss, refusing unbound routing | session=%s provider=%s model=%s", truncateSessionID(primaryID), provider, model)
		return nil, unboundKeepaliveError()
	}
	for _, auth := range available {
		if auth != nil && auth.ID == cachedAuthID {
			if cachedCrossAccount && opts.Metadata != nil {
				opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
			}
			entry.Infof("session-affinity: keepalive read-only hit | session=%s auth=%s provider=%s model=%s", truncateSessionID(primaryID), auth.ID, provider, model)
			return auth, nil
		}
	}
	if errAvailable != nil {
		return nil, errAvailable
	}
	errBound := s.unavailableBoundAuthError(ctx, availabilityCandidates, model, opts, cachedAuthID, now)
	entry.Infof("session-affinity: keepalive bound auth unavailable, refusing failover | session=%s bound_auth=%s code=%s provider=%s model=%s", truncateSessionID(primaryID), cachedAuthID, errBound.Code, provider, model)
	return nil, errBound
}

func (s *SessionAffinitySelector) pickLCP(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth, entry *log.Entry, reservation **weightedReservation, isKeepalive bool, canPropagateSelectionID bool) (*Auth, bool, error) {
	if s == nil || s.matcher == nil {
		return nil, false, nil
	}
	lcpProvider := effectiveLCPProvider(provider, auths)
	namespace := s.lcpNamespaceForProvider(lcpProvider, model, opts.Metadata)
	if namespace == "" {
		return nil, false, nil
	}
	turns := cliproxysession.ExtractCanonicalTurns(opts.SourceFormat, opts.OriginalRequest)
	if len(turns) == 0 {
		return nil, false, nil
	}
	fingerprints, minPrefixLength, tailFingerprints, envDigest := s.matcher.PrepareExt(turns)
	if len(fingerprints) == 0 || minPrefixLength <= 0 || minPrefixLength > len(fingerprints) {
		return nil, false, nil
	}
	startGen := s.matcher.CurrentGeneration()
	if opts.Metadata != nil {
		opts.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey] = lcpProvider
		opts.Metadata[lcpReleaseGenerationMetadataKey] = startGen
		delete(opts.Metadata, cliproxyexecutor.LCPAccessGenerationMetadataKey)
		delete(opts.Metadata, lcpAntigravityMirrorMetadataKey)
		delete(opts.Metadata, lcpAntigravityMirrorGenerationMetadataKey)
		opts.Metadata[cliproxyexecutor.LCPFingerprintMetadataKey] = fingerprints
		opts.Metadata[cliproxyexecutor.LCPMinPrefixLengthMetadataKey] = minPrefixLength
		opts.Metadata[cliproxyexecutor.LCPTailFingerprintsMetadataKey] = tailFingerprints
		opts.Metadata[cliproxyexecutor.LCPEnvironmentDigestMetadataKey] = envDigest
	}

	availabilityCandidates := auths
	if _, weighted := s.fallback.(*WeightedRoundRobinSelector); weighted {
		availabilityCandidates = positiveWeightAuths(auths)
	}
	now := time.Now()
	available, errAvailable := getSelectorAvailableAuthsAcrossPriorities(ctx, availabilityCandidates, provider, model, now)
	if errAvailable != nil && !s.rebindNeverForModel(model) && !isKeepalive {
		return nil, true, errAvailable
	}

	preferExactModel := s.hasPerModelRebindNever()
	var agNamespace string
	if lcpProvider == "mixed" || (preferExactModel && lcpProvider == "antigravity") {
		if _, hasAG := antigravityAffinityProviders(provider, auths); hasAG || (isKeepalive && isAntigravityKeepaliveMarked(opts.Metadata)) {
			if ns := lcpAffinityNamespace("antigravity", model, opts.Metadata); ns != "" && ns != namespace {
				agNamespace = ns
			}
		}
	}
	if opts.Metadata != nil {
		delete(opts.Metadata, lcpSkipOnResultTouchMetadataKey)
	}
	var preservedAuthID string
	var failedOverFromAuthID string
	var matchedCrossAccount bool
	var match cliproxysession.MerklePrefixMatch
	var ok bool
	matchedNamespace := namespace
	if isKeepalive {
		match, ok = s.matcher.PeekFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength)
		if agNamespace != "" && (!preferExactModel || !ok) {
			if agMatch, okAG := s.matcher.PeekFingerprintsWithContext(agNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength); okAG {
				if !ok || (!preferExactModel && preferAntigravityLCPMatch(match, agMatch)) {
					match, ok = agMatch, true
					matchedNamespace = agNamespace
				}
			}
		}
	} else if agNamespace != "" {
		if preferExactModel {
			if exactMatch, okExact := s.matcher.MatchFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength); okExact {
				match, ok = exactMatch, true
				matchedNamespace = namespace
			} else if agMatch, okAG := s.matcher.MatchFingerprintsWithContext(agNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength); okAG {
				match, ok = agMatch, true
				matchedNamespace = agNamespace
			}
		} else {
			mixedPeek, okMixed := s.matcher.PeekFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength)
			agPeek, okAG := s.matcher.PeekFingerprintsWithContext(agNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength)
			if okAG && (!okMixed || preferAntigravityLCPMatch(mixedPeek, agPeek)) {
				if agMatch, okMatch := s.matcher.MatchFingerprintsWithContext(agNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength); okMatch {
					match, ok = agMatch, true
					matchedNamespace = agNamespace
				} else if okMixed {
					if mixedMatch, okMixedMatch := s.matcher.MatchFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength); okMixedMatch {
						match, ok = mixedMatch, true
						matchedNamespace = namespace
					}
				}
			} else if okMixed {
				if mixedMatch, okMatch := s.matcher.MatchFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength); okMatch {
					match, ok = mixedMatch, true
					matchedNamespace = namespace
				} else if okAG {
					if agMatch, okAGMatch := s.matcher.MatchFingerprintsWithContext(agNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength); okAGMatch {
						match, ok = agMatch, true
						matchedNamespace = agNamespace
					}
				}
			}
		}
	} else {
		match, ok = s.matcher.MatchFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength)
	}
	if ok && isKeepalive {
		keepaliveSessionID := strings.TrimSpace(match.BoundSessionID)
		if keepaliveSessionID == "" {
			if match.IsFork && strings.TrimSpace(match.ParentSessionID) != "" {
				keepaliveSessionID = strings.TrimSpace(match.ParentSessionID)
			} else {
				keepaliveSessionID = strings.TrimSpace(match.SessionID)
			}
		}
		var (
			latestBinding cliproxysession.MerkleSessionBinding
			okLatest      bool
		)
		if preferExactModel && matchedNamespace != "" {
			latestBinding, okLatest = s.matcher.PeekLatestSessionBindingInNamespace(matchedNamespace, keepaliveSessionID)
		} else {
			latestBinding, okLatest = s.matcher.PeekLatestSessionBinding(keepaliveSessionID)
		}
		if latestBinding.Ambiguous || !okLatest || !isRealHomeBoundAuthID(latestBinding.AuthID) {
			entry.Debugf("session-affinity: keepalive LCP binding ambiguous or unbound, refusing routing | session=%s provider=%s model=%s", truncateSessionID(keepaliveSessionID), provider, model)
			return nil, true, unboundKeepaliveError()
		}
		boundAuthID := strings.TrimSpace(latestBinding.AuthID)
		boundCrossAccount := match.CrossAccount || latestBinding.CrossAccount
		for _, auth := range available {
			if auth == nil || auth.ID != boundAuthID {
				continue
			}
			if keepaliveSessionID != "" && opts.Metadata != nil {
				opts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey] = keepaliveSessionID
				opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = keepaliveSessionID
			}
			if boundCrossAccount && opts.Metadata != nil {
				opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
			}
			entry.Infof("session-affinity: keepalive LCP read-only hit | session=%s prefix=%d auth=%s provider=%s model=%s", truncateSessionID(keepaliveSessionID), match.PrefixLength, auth.ID, provider, model)
			return auth, true, nil
		}
		errBound := s.unavailableBoundAuthError(ctx, availabilityCandidates, model, opts, boundAuthID, now)
		entry.Infof("session-affinity: keepalive LCP bound auth unavailable, refusing failover | session=%s bound_auth=%s code=%s provider=%s model=%s", truncateSessionID(keepaliveSessionID), boundAuthID, errBound.Code, provider, model)
		return nil, true, errBound
	}
	if ok {
		matchedCrossAccount = match.CrossAccount
		for _, auth := range available {
			if auth == nil || auth.ID != match.AuthID {
				continue
			}
			if match.SessionID != "" {
				opts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey] = match.SessionID
				opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = match.SessionID
			}
			if match.CrossAccount && opts.Metadata != nil {
				opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
			}
			if match.ParentSessionID != "" {
				opts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey] = match.ParentSessionID
			} else if opts.Metadata != nil {
				delete(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
			}
			if opts.Metadata != nil {
				setLCPAccessGeneration(opts.Metadata, matchedNamespace == agNamespace, match.AccessNumber)
				if agNamespace != "" && isAntigravityAuth(auth) {
					opts.Metadata[lcpAntigravityMirrorMetadataKey] = true
				}
			}
			if match.IsFork {
				if opts.Metadata != nil {
					opts.Metadata[cliproxyexecutor.IsForkMetadataKey] = true
					delete(opts.Metadata, cliproxyexecutor.IsCompactionMetadataKey)
					opts.Metadata[cliproxyexecutor.NodeKindMetadataKey] = "fork"
				}
				entry.Infof("session-affinity: LCP fork hit | session=%s parent=%s prefix=%d auth=%s provider=%s model=%s", truncateSessionID(match.SessionID), truncateSessionID(match.ParentSessionID), match.PrefixLength, auth.ID, provider, model)
			} else if match.IsCompaction {
				if opts.Metadata != nil {
					opts.Metadata[cliproxyexecutor.IsCompactionMetadataKey] = true
					delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
					opts.Metadata[cliproxyexecutor.NodeKindMetadataKey] = "compaction"
				}
				entry.Infof("session-affinity: LCP compaction hit | session=%s parent=%s prefix=%d auth=%s provider=%s model=%s", truncateSessionID(match.SessionID), truncateSessionID(match.ParentSessionID), match.PrefixLength, auth.ID, provider, model)
			} else {
				if opts.Metadata != nil {
					delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
					delete(opts.Metadata, cliproxyexecutor.IsCompactionMetadataKey)
					delete(opts.Metadata, cliproxyexecutor.NodeKindMetadataKey)
				}
				entry.Infof("session-affinity: LCP cache hit | session=%s prefix=%d auth=%s provider=%s model=%s", truncateSessionID(match.SessionID), match.PrefixLength, auth.ID, provider, model)
			}
			picked, errPick := s.pickWithAffinityReservation(ctx, provider, model, opts, available, auth, reservation)
			return picked, true, errPick
		}

		if !match.IsFork && s.rebindNeverForModel(model) && match.AuthID != "" {
			if bindRes, boundOK := s.matcher.BindFingerprintsWithSessionIDIfNotReleased(matchedNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, match.AuthID, match.SessionID, startGen); boundOK && bindRes.SessionID != "" {
				opts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey] = bindRes.SessionID
				opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = bindRes.SessionID
				if bindRes.ParentSessionID != "" {
					opts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey] = bindRes.ParentSessionID
				} else if opts.Metadata != nil {
					delete(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
				}
				if opts.Metadata != nil {
					setLCPAccessGeneration(opts.Metadata, matchedNamespace == agNamespace, bindRes.AccessNumber)
					if agNamespace != "" && isAntigravityAuthID(auths, match.AuthID) {
						opts.Metadata[lcpAntigravityMirrorMetadataKey] = true
						otherNamespace := agNamespace
						if matchedNamespace == agNamespace {
							otherNamespace = namespace
						}
						if otherBind, bound := s.matcher.BindFingerprintsWithSessionIDIfNotReleased(otherNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, match.AuthID, bindRes.SessionID, startGen); bound {
							setLCPAccessGeneration(opts.Metadata, otherNamespace == agNamespace, otherBind.AccessNumber)
						}
					}
				}
				if bindRes.IsCompaction {
					if opts.Metadata != nil {
						opts.Metadata[cliproxyexecutor.IsCompactionMetadataKey] = true
						delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
						opts.Metadata[cliproxyexecutor.NodeKindMetadataKey] = "compaction"
					}
				} else if opts.Metadata != nil {
					delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
					delete(opts.Metadata, cliproxyexecutor.IsCompactionMetadataKey)
					delete(opts.Metadata, cliproxyexecutor.NodeKindMetadataKey)
				}
			}
			errBound := s.unavailableBoundAuthError(ctx, availabilityCandidates, model, opts, match.AuthID, now)
			entry.Infof("session-affinity: LCP cache hit but bound auth unavailable, refusing failover | session=%s bound_auth=%s code=%s provider=%s model=%s", truncateSessionID(match.SessionID), match.AuthID, errBound.Code, provider, model)
			return nil, true, errBound
		}
		if match.AuthID != "" {
			failedOverFromAuthID = match.AuthID
		} else if match.PreviousAuthID != "" {
			failedOverFromAuthID = match.PreviousAuthID
		}
		if !match.IsFork && match.AuthID != "" && s.shouldPreserveBindingWhenUnavailable(ctx, availabilityCandidates, model, opts, match.AuthID, now) {
			preservedAuthID = match.AuthID
		}
	}

	if isKeepalive {
		entry.Debugf("session-affinity: keepalive LCP cache miss, refusing unbound routing | provider=%s model=%s", provider, model)
		return nil, true, unboundKeepaliveError()
	}
	if errAvailable != nil {
		return nil, true, errAvailable
	}
	fallbackAuths := highestPriorityAuths(available)
	var (
		auth          *Auth
		calledAdvisor bool
		reportOutcome func(result string, selectionID string)
		errPick       error
	)
	if preservedAuthID != "" {
		auth, errPick = s.pickWithAffinityReservation(ctx, provider, model, opts, fallbackAuths, nil, reservation)
	} else {
		auth, calledAdvisor, reportOutcome, errPick = s.pickNewOrReplacedBinding(ctx, provider, model, opts, available, fallbackAuths, reservation)
	}
	if errPick != nil {
		return nil, true, errPick
	}
	if auth == nil {
		return nil, true, &Error{Code: "auth_not_found", Message: "selector returned no auth"}
	}
	if !ok {
		mergeReleasedLCP := func(targetNS string) {
			if targetNS == "" {
				return
			}
			prevAuthID, prevXA, hasReleased := s.matcher.ReleasedHistory(targetNS, fingerprints, minPrefixLength)
			if !hasReleased {
				return
			}
			if prevXA {
				matchedCrossAccount = true
			}
			if prevAuthID != "" {
				if failedOverFromAuthID == "" {
					failedOverFromAuthID = prevAuthID
				} else if failedOverFromAuthID != prevAuthID {
					matchedCrossAccount = true
				}
			}
		}
		mergeReleasedLCP(namespace)
		mergeReleasedLCP(agNamespace)
	}
	var (
		bindRes             cliproxysession.MerklePrefixBindResult
		boundOK             bool
		primaryGen          uint64
		agMirrorGen         uint64
		crossAccount        bool
		bindingCrossAccount bool
		bindAuthID          string
		mirrorAG            bool
	)
	if calledAdvisor {
		const maxConcurrentLCPAttempts = 4
		replaceableAuthIDs := make(map[string]struct{}, 2)
		if ok && match.AuthID != "" {
			replaceableAuthIDs[match.AuthID] = struct{}{}
		}
		for attempt := 0; attempt < maxConcurrentLCPAttempts; attempt++ {
			crossAccount = matchedCrossAccount || (failedOverFromAuthID != "" && auth.ID != failedOverFromAuthID)
			bindingCrossAccount = matchedCrossAccount || crossAccount
			bindAuthID = auth.ID
			mirrorAG = agNamespace != "" && isAntigravityAuthID(auths, bindAuthID)
			primaryTargetNS := namespace
			secondaryTargetNS := agNamespace
			if mirrorAG && matchedNamespace == agNamespace {
				primaryTargetNS = agNamespace
				secondaryTargetNS = namespace
			}
			mirrorSecondary := mirrorAG && secondaryTargetNS != "" && secondaryTargetNS != primaryTargetNS
			preferredBindSessionID := ""
			if ok && !match.IsFork && !(preferExactModel && matchedNamespace == agNamespace && bindingCrossAccount) && matchedNamespace == primaryTargetNS {
				preferredBindSessionID = match.SessionID
			}
			var (
				secondaryRes    cliproxysession.MerklePrefixBindResult
				existingMatch   cliproxysession.MerklePrefixMatch
				concurrentNS    string
				secondaryBound  bool
				concurrentMatch bool
			)
			bindRes, secondaryRes, existingMatch, concurrentNS, boundOK, secondaryBound, concurrentMatch = s.matcher.BindFingerprintsWithSessionIDIfUnchanged(
				primaryTargetNS, secondaryTargetNS, mirrorSecondary,
				fingerprints, tailFingerprints, envDigest, minPrefixLength,
				bindAuthID, preferredBindSessionID, startGen, replaceableAuthIDs,
			)
			if !concurrentMatch {
				if primaryTargetNS == agNamespace {
					agMirrorGen = bindRes.AccessNumber
					if secondaryBound {
						primaryGen = secondaryRes.AccessNumber
					}
				} else {
					primaryGen = bindRes.AccessNumber
					if secondaryBound {
						agMirrorGen = secondaryRes.AccessNumber
					}
				}
				if opts.Metadata != nil && crossAccount {
					opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
				}
				break
			}
			releaseAffinityReservation(reservation)
			if existingAuth := pickSchedulerAuthByID(available, existingMatch.AuthID); existingAuth != nil {
				if refreshed, okRefreshed := s.matcher.MatchFingerprintsWithContext(concurrentNS, fingerprints, tailFingerprints, envDigest, minPrefixLength); okRefreshed && refreshed.AuthID == existingAuth.ID {
					existingMatch = refreshed
				}
				if opts.Metadata != nil {
					if existingMatch.SessionID != "" {
						opts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey] = existingMatch.SessionID
						opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = existingMatch.SessionID
					}
					if existingMatch.CrossAccount {
						opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
					}
					if existingMatch.ParentSessionID != "" {
						opts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey] = existingMatch.ParentSessionID
					} else {
						delete(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
					}
					setLCPAccessGeneration(opts.Metadata, concurrentNS == agNamespace, existingMatch.AccessNumber)
					if agNamespace != "" && isAntigravityAuth(existingAuth) {
						opts.Metadata[lcpAntigravityMirrorMetadataKey] = true
					}
					if existingMatch.IsFork {
						opts.Metadata[cliproxyexecutor.IsForkMetadataKey] = true
						delete(opts.Metadata, cliproxyexecutor.IsCompactionMetadataKey)
						opts.Metadata[cliproxyexecutor.NodeKindMetadataKey] = "fork"
					} else if existingMatch.IsCompaction {
						opts.Metadata[cliproxyexecutor.IsCompactionMetadataKey] = true
						delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
						opts.Metadata[cliproxyexecutor.NodeKindMetadataKey] = "compaction"
					} else {
						delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
						delete(opts.Metadata, cliproxyexecutor.IsCompactionMetadataKey)
						delete(opts.Metadata, cliproxyexecutor.NodeKindMetadataKey)
					}
				}
				entry.Infof("session-affinity: adopted concurrent LCP binding after advisor | session=%s prefix=%d auth=%s provider=%s model=%s", truncateSessionID(existingMatch.SessionID), existingMatch.PrefixLength, existingAuth.ID, provider, model)
				picked, errReserve := s.pickWithAffinityReservation(ctx, provider, model, opts, available, existingAuth, reservation)
				emitSessionBindingOutcome(reportOutcome, opts, pluginapi.SessionBindingOutcomeSuperseded, canPropagateSelectionID && errReserve == nil && picked != nil)
				return picked, true, errReserve
			}
			if !existingMatch.IsFork && s.rebindNeverForModel(model) {
				errBound := s.unavailableBoundAuthError(ctx, availabilityCandidates, model, opts, existingMatch.AuthID, now)
				entry.Infof("session-affinity: concurrent LCP binding auth unavailable, refusing failover | session=%s bound_auth=%s code=%s provider=%s model=%s", truncateSessionID(existingMatch.SessionID), existingMatch.AuthID, errBound.Code, provider, model)
				emitSessionBindingOutcome(reportOutcome, opts, pluginapi.SessionBindingOutcomeSuperseded, false)
				return nil, true, errBound
			}
			if !existingMatch.IsFork && s.shouldPreserveBindingWhenUnavailable(ctx, availabilityCandidates, model, opts, existingMatch.AuthID, now) {
				failoverAuth, errFailover := s.pickWithAffinityReservation(ctx, provider, model, opts, fallbackAuths, nil, reservation)
				if errFailover != nil || failoverAuth == nil {
					emitSessionBindingOutcome(reportOutcome, opts, pluginapi.SessionBindingOutcomeSuperseded, false)
					return failoverAuth, true, errFailover
				}
				failoverXA := existingMatch.CrossAccount || failoverAuth.ID != existingMatch.AuthID
				if opts.Metadata != nil {
					if failoverXA {
						opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
					}
					opts.Metadata[lcpSkipOnResultTouchMetadataKey] = true
				}
				entry.Infof("session-affinity: concurrent LCP binding auth transiently unavailable, failover without rebinding | session=%s bound_auth=%s failover_auth=%s provider=%s model=%s", truncateSessionID(existingMatch.SessionID), existingMatch.AuthID, failoverAuth.ID, provider, model)
				emitSessionBindingOutcome(reportOutcome, opts, pluginapi.SessionBindingOutcomeSuperseded, canPropagateSelectionID)
				return failoverAuth, true, nil
			}
			replaceableAuthIDs[existingMatch.AuthID] = struct{}{}
			failedOverFromAuthID = existingMatch.AuthID
			matchedCrossAccount = matchedCrossAccount || existingMatch.CrossAccount
			auth, errPick = s.pickWithAffinityReservation(ctx, provider, model, opts, available, auth, reservation)
			if errPick != nil || auth == nil {
				emitSessionBindingOutcome(reportOutcome, opts, pluginapi.SessionBindingOutcomeUnbound, false)
				return auth, true, errPick
			}
			if attempt == maxConcurrentLCPAttempts-1 {
				crossAccount = matchedCrossAccount || (failedOverFromAuthID != "" && auth.ID != failedOverFromAuthID)
				if opts.Metadata != nil && crossAccount {
					opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
				}
				boundOK = false
				bindRes = cliproxysession.MerklePrefixBindResult{}
			}
		}
	} else {
		crossAccount = matchedCrossAccount || (failedOverFromAuthID != "" && auth.ID != failedOverFromAuthID)
		if opts.Metadata != nil && crossAccount {
			opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
		}
		bindAuthID = auth.ID
		if preservedAuthID != "" {
			bindAuthID = preservedAuthID
		}
		mirrorAG = agNamespace != "" && isAntigravityAuthID(auths, bindAuthID)
		if !mirrorAG && agNamespace != "" && preservedAuthID != "" {
			// Prevalidated calls omit unavailable credentials from auths; preserve the shared AG mirror anyway.
			if lcpProvider == "antigravity" || matchedNamespace == agNamespace {
				mirrorAG = true
			} else if match.SessionID != "" {
				if agBinding, okAGBinding := s.matcher.PeekLatestSessionBindingInNamespace(agNamespace, match.SessionID); okAGBinding && agBinding.AuthID == bindAuthID {
					mirrorAG = true
				}
			}
		}
		// A transient failover leaves the prefix on its credential; only an earlier switch is kept.
		bindingCrossAccount = matchedCrossAccount || (crossAccount && preservedAuthID == "")
		preferredBindSessionID := ""
		if ok && !match.IsFork && !(preferExactModel && matchedNamespace == agNamespace && bindingCrossAccount) {
			primaryTargetNS := namespace
			if mirrorAG && matchedNamespace == agNamespace {
				primaryTargetNS = agNamespace
			}
			if matchedNamespace == primaryTargetNS {
				preferredBindSessionID = match.SessionID
			}
		}
		if mirrorAG && matchedNamespace == agNamespace {
			bindRes, boundOK = s.matcher.BindFingerprintsWithSessionIDIfNotReleased(agNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, bindAuthID, preferredBindSessionID, startGen)
			agMirrorGen = bindRes.AccessNumber
			if boundOK && bindRes.SessionID != "" {
				if primaryBind, okPrimary := s.matcher.BindFingerprintsWithSessionIDIfNotReleased(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, bindAuthID, bindRes.SessionID, startGen); okPrimary {
					primaryGen = primaryBind.AccessNumber
				}
			}
		} else {
			bindRes, boundOK = s.matcher.BindFingerprintsWithSessionIDIfNotReleased(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, bindAuthID, preferredBindSessionID, startGen)
			primaryGen = bindRes.AccessNumber
			if boundOK && mirrorAG && bindRes.SessionID != "" {
				if agBind, okAG := s.matcher.BindFingerprintsWithSessionIDIfNotReleased(agNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, bindAuthID, bindRes.SessionID, startGen); okAG {
					agMirrorGen = agBind.AccessNumber
				}
			}
		}
	}
	// Do not let a transient failover success touch or create LCP bindings for the failover credential.
	if (!boundOK || preservedAuthID != "") && opts.Metadata != nil {
		opts.Metadata[lcpSkipOnResultTouchMetadataKey] = true
	}
	if bindRes.SessionID != "" {
		if bindingCrossAccount {
			s.matcher.MarkCrossAccountFingerprints(namespace, fingerprints)
			s.matcher.MarkCrossAccountSession(namespace, bindRes.SessionID)
			if mirrorAG {
				s.matcher.MarkCrossAccountFingerprints(agNamespace, fingerprints)
				s.matcher.MarkCrossAccountSession(agNamespace, bindRes.SessionID)
			}
		}
		if opts.Metadata != nil {
			opts.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey] = bindRes.SessionID
			opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = bindRes.SessionID
			if bindRes.ParentSessionID != "" {
				opts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey] = bindRes.ParentSessionID
			} else {
				delete(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
			}
			setLCPAccessGeneration(opts.Metadata, false, primaryGen)
			if mirrorAG {
				opts.Metadata[lcpAntigravityMirrorMetadataKey] = true
				setLCPAccessGeneration(opts.Metadata, true, agMirrorGen)
			}

		}
		if preservedAuthID != "" {
			if bindRes.IsCompaction {
				if opts.Metadata != nil {
					opts.Metadata[cliproxyexecutor.IsCompactionMetadataKey] = true
					delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
					opts.Metadata[cliproxyexecutor.NodeKindMetadataKey] = "compaction"
				}
			} else if opts.Metadata != nil {
				delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
				delete(opts.Metadata, cliproxyexecutor.IsCompactionMetadataKey)
				delete(opts.Metadata, cliproxyexecutor.NodeKindMetadataKey)
			}
			entry.Infof("session-affinity: LCP cache hit but auth transiently unavailable, failover without rebinding | session=%s bound_auth=%s failover_auth=%s provider=%s model=%s", truncateSessionID(bindRes.SessionID), preservedAuthID, auth.ID, provider, model)
		} else if bindRes.IsFork {
			if opts.Metadata != nil {
				opts.Metadata[cliproxyexecutor.IsForkMetadataKey] = true
				delete(opts.Metadata, cliproxyexecutor.IsCompactionMetadataKey)
				opts.Metadata[cliproxyexecutor.NodeKindMetadataKey] = "fork"
			}
			entry.Infof("session-affinity: LCP fork bound to new auth | session=%s parent=%s auth=%s provider=%s model=%s", truncateSessionID(bindRes.SessionID), truncateSessionID(bindRes.ParentSessionID), auth.ID, provider, model)
		} else if bindRes.IsCompaction {
			if opts.Metadata != nil {
				opts.Metadata[cliproxyexecutor.IsCompactionMetadataKey] = true
				delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
				opts.Metadata[cliproxyexecutor.NodeKindMetadataKey] = "compaction"
			}
			entry.Infof("session-affinity: LCP compaction bound to new auth | session=%s parent=%s auth=%s provider=%s model=%s", truncateSessionID(bindRes.SessionID), truncateSessionID(bindRes.ParentSessionID), auth.ID, provider, model)
		} else {
			if opts.Metadata != nil {
				delete(opts.Metadata, cliproxyexecutor.IsForkMetadataKey)
				delete(opts.Metadata, cliproxyexecutor.IsCompactionMetadataKey)
				delete(opts.Metadata, cliproxyexecutor.NodeKindMetadataKey)
			}
			entry.Infof("session-affinity: LCP cache miss, new binding | session=%s auth=%s provider=%s model=%s", truncateSessionID(bindRes.SessionID), auth.ID, provider, model)
		}
	} else if opts.Metadata != nil {
		delete(opts.Metadata, lcpAntigravityMirrorMetadataKey)
		delete(opts.Metadata, lcpAntigravityMirrorGenerationMetadataKey)
	}
	if reportOutcome != nil {
		outcome := pluginapi.SessionBindingOutcomeUnbound
		if boundOK {
			outcome = pluginapi.SessionBindingOutcomeApplied
		}
		emitSessionBindingOutcome(reportOutcome, opts, outcome, canPropagateSelectionID)
	}
	return auth, true, nil
}

const (
	// The release fence is independent of the namespace-specific rollback generations.
	lcpReleaseGenerationMetadataKey           = "session_affinity_lcp_release_generation"
	lcpAntigravityMirrorMetadataKey           = "session_affinity_lcp_antigravity_mirror"
	lcpAntigravityMirrorGenerationMetadataKey = "session_affinity_lcp_antigravity_mirror_generation"
	lcpSkipOnResultTouchMetadataKey           = "session_affinity_lcp_skip_on_result_touch"
)

// A zero generation means this attempt did not touch the namespace.
func setLCPAccessGeneration(metadata map[string]any, mirror bool, generation uint64) {
	key := cliproxyexecutor.LCPAccessGenerationMetadataKey
	if mirror {
		key = lcpAntigravityMirrorGenerationMetadataKey
	}
	if generation == 0 {
		delete(metadata, key)
	} else {
		metadata[key] = generation
	}
}

func preferAntigravityLCPMatch(baseMatch, agMatch cliproxysession.MerklePrefixMatch) bool {
	if (agMatch.AuthID != "") != (baseMatch.AuthID != "") {
		return agMatch.AuthID != ""
	}
	if agMatch.PrefixLength != baseMatch.PrefixLength {
		return agMatch.PrefixLength > baseMatch.PrefixLength
	}
	return agMatch.AccessNumber > baseMatch.AccessNumber
}

func isAntigravityAuth(auth *Auth) bool {
	return auth != nil && canonicalSchedulingProvider(executorKeyFromAuth(auth)) == "antigravity"
}

func isAntigravityAuthID(auths []*Auth, authID string) bool {
	if authID == "" {
		return false
	}
	for _, candidate := range auths {
		if candidate != nil && candidate.ID == authID {
			return isAntigravityAuth(candidate)
		}
	}
	return false
}

func canonicalLCPProvider(provider string) string {
	provider = canonicalSchedulingProvider(provider)
	switch provider {
	case "google", "gemini":
		return "gemini"
	case "codex", "openai":
		return "openai"
	case "claude", "anthropic":
		return "claude"
	case "devin":
		return "devin"
	default:
		return provider
	}
}

func effectiveLCPProvider(provider string, auths []*Auth) string {
	canonical := canonicalLCPProvider(provider)
	if canonical != "mixed" {
		return canonical
	}
	hasAntigravity := false
	for _, candidate := range auths {
		if candidate == nil {
			continue
		}
		candidateProvider := canonicalSchedulingProvider(executorKeyFromAuth(candidate))
		if candidateProvider == "" {
			continue
		}
		if candidateProvider != "antigravity" {
			return canonical
		}
		hasAntigravity = true
	}
	if hasAntigravity {
		return "antigravity"
	}
	return canonical
}

func antigravityAffinityProviders(provider string, auths []*Auth) (map[string]struct{}, bool) {
	schedulingProvider := canonicalSchedulingProvider(provider)
	if schedulingProvider == "antigravity" {
		return map[string]struct{}{"antigravity": {}}, true
	}
	if schedulingProvider == "mixed" {
		for _, candidate := range auths {
			if candidate != nil && canonicalSchedulingProvider(executorKeyFromAuth(candidate)) == "antigravity" {
				return map[string]struct{}{"antigravity": {}}, true
			}
		}
	}
	return nil, false
}

func antigravityAffinityProvidersForOptions(provider string, auths []*Auth, opts cliproxyexecutor.Options) (map[string]struct{}, bool) {
	if agProviders, ok := antigravityAffinityProviders(provider, auths); ok {
		return agProviders, true
	}
	if canonicalSchedulingProvider(provider) == "mixed" && isAntigravityKeepaliveMarked(opts.Metadata) {
		return map[string]struct{}{"antigravity": {}}, true
	}
	return nil, false
}

func lcpExactModelNamespace(provider, model string, metadata map[string]any) string {
	provider = canonicalLCPProvider(provider)
	model = canonicalModelKey(model)
	callerScope := sessionMetadataString(metadata, cliproxyexecutor.CallerScopeMetadataKey)
	if provider == "" || model == "" || callerScope == "" {
		return ""
	}
	return strings.Join([]string{"lcp:v1", provider, model, callerScope}, "::")
}

func lcpAffinityNamespace(provider, model string, metadata map[string]any) string {
	provider = canonicalLCPProvider(provider)
	model = canonicalModelKey(model)
	if provider == "antigravity" {
		model = "*"
	}
	callerScope := sessionMetadataString(metadata, cliproxyexecutor.CallerScopeMetadataKey)
	if provider == "" || model == "" || callerScope == "" {
		return ""
	}
	return strings.Join([]string{"lcp:v1", provider, model, callerScope}, "::")
}

func (s *SessionAffinitySelector) lcpNamespaceForProvider(provider, model string, metadata map[string]any) string {
	if s != nil && s.hasPerModelRebindNever() && canonicalLCPProvider(provider) == "antigravity" {
		return lcpExactModelNamespace("antigravity", model, metadata)
	}
	return lcpAffinityNamespace(provider, model, metadata)
}

func parseLCPNamespace(ns string) (provider, model, callerScope string, ok bool) {
	if !strings.HasPrefix(ns, "lcp:v1::") {
		return "", "", "", false
	}
	rest := strings.TrimPrefix(ns, "lcp:v1::")
	nsProvider, rest, found := strings.Cut(rest, "::")
	if !found {
		return "", "", "", false
	}
	lastIdx := strings.LastIndex(rest, "::")
	if lastIdx < 0 {
		return nsProvider, rest, "", true
	}
	nsModel := rest[:lastIdx]
	nsCallerScope := rest[lastIdx+2:]
	return nsProvider, nsModel, nsCallerScope, true
}

func lcpFingerprintsFromMetadata(metadata map[string]any) ([]string, int) {
	if metadata == nil {
		return nil, 0
	}
	rawFingerprints, ok := metadata[cliproxyexecutor.LCPFingerprintMetadataKey]
	if !ok || rawFingerprints == nil {
		return nil, 0
	}
	var fingerprints []string
	switch v := rawFingerprints.(type) {
	case []string:
		fingerprints = v
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				fingerprints = append(fingerprints, s)
			}
		}
	}
	minPrefixLength, _ := metadata[cliproxyexecutor.LCPMinPrefixLengthMetadataKey].(int)
	return fingerprints, minPrefixLength
}

func sessionMetadataString(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	value, ok := metadata[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

func selectorLogEntry(ctx context.Context) *log.Entry {
	if ctx == nil {
		return log.NewEntry(log.StandardLogger())
	}
	if reqID := logging.GetRequestID(ctx); reqID != "" {
		return log.WithField("request_id", reqID)
	}
	return log.NewEntry(log.StandardLogger())
}

// truncateSessionID shortens session ID for logging (first 8 chars + "...")
func truncateSessionID(id string) string {
	if len(id) <= 20 {
		return id
	}
	return id[:8] + "..."
}

// Stop releases resources held by the selector.
func (s *SessionAffinitySelector) Stop() {
	if s == nil {
		return
	}
	if s.cache != nil {
		s.cache.Stop()
	}
	if s.matcher != nil {
		s.matcher.Clear()
	}
}

// SessionAffinityInvalidationResult reports how many session-affinity bindings
// were released across the cache and LCP layers.
type SessionAffinityInvalidationResult struct {
	Removed      int
	CacheRemoved int
	LCPRemoved   int
	Active       bool
}

func sessionAffinityCandidateIDs(sessionID string) []string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil
	}
	candidatePrefixes := cliproxysession.CandidateSessionPrefixes
	hasKnownPrefix := false
	for _, p := range candidatePrefixes {
		if strings.HasPrefix(sessionID, p) {
			hasKnownPrefix = true
			break
		}
	}
	if hasKnownPrefix {
		return []string{sessionID}
	}
	candidates := make([]string, 0, len(candidatePrefixes)+1)
	candidates = append(candidates, sessionID)
	for _, p := range candidatePrefixes {
		candidates = append(candidates, p+sessionID)
	}
	return candidates
}

// InvalidateAuth removes all session bindings for a specific auth.
// Called when an auth becomes rate-limited or unavailable.
func (s *SessionAffinitySelector) InvalidateAuth(authID string) {
	_ = s.InvalidateAuthCount(authID)
}

// InvalidateAuthCount removes all session bindings for authID across both the
// cache and LCP layers and returns per-layer removal counts.
func (s *SessionAffinitySelector) InvalidateAuthCount(authID string) SessionAffinityInvalidationResult {
	if s == nil {
		return SessionAffinityInvalidationResult{}
	}
	res := SessionAffinityInvalidationResult{Active: true}
	if authID == "" {
		return res
	}
	if s.cache != nil {
		res.CacheRemoved = s.cache.InvalidateAuthCount(authID)
	}
	if s.matcher != nil {
		res.LCPRemoved = s.matcher.InvalidateAuthCount(authID)
	}
	res.Removed = res.CacheRemoved + res.LCPRemoved
	return res
}

// InvalidateDisabledAuth removes rebind-eligible session bindings for an
// automatically disabled credential while preserving bindings protected by
// global or per-model rebind-on: never policy.
func (s *SessionAffinitySelector) InvalidateDisabledAuth(authID string) {
	_, _ = s.invalidateDisabledAuthWithProtectedModels(authID)
}

// invalidateDisabledAuthWithProtectedModels captures a single immutable snapshot of
// the per-model rebind-on: never policy and uses it consistently for cache invalidation,
// LCP invalidation, and returning the exact excluded model list for plugin release sync.
func (s *SessionAffinitySelector) invalidateDisabledAuthWithProtectedModels(authID string) (bool, []string) {
	if s == nil || authID == "" || s.rebindOnNever {
		return false, nil
	}
	protectedModels := s.rebindOnNeverModels.Load()
	if protectedModels == nil || len(protectedModels.models) == 0 {
		_ = s.InvalidateAuthCount(authID)
		return true, nil
	}
	isProtected := func(model string) bool {
		key := canonicalModelLookupKey(model)
		if key == "" {
			return false
		}
		_, ok := protectedModels.models[key]
		return ok
	}
	if s.cache != nil {
		_ = s.cache.invalidateAuthUnprotectedWithModels(authID, protectedModels.models)
	}
	if s.matcher != nil {
		_ = s.matcher.InvalidateAuthWhere(authID, func(ns string) bool {
			_, model, _, ok := parseLCPNamespace(ns)
			if !ok {
				return true
			}
			return !isProtected(model)
		})
	}
	models := make([]string, 0, len(protectedModels.models))
	for modelKey := range protectedModels.models {
		models = append(models, modelKey)
	}
	sort.Strings(models)
	return true, models
}

// InvalidateSession removes all session-affinity bindings belonging to sessionID
// across both the cache and LCP layers without disturbing unrelated sessions or
// subagent bindings.
func (s *SessionAffinitySelector) InvalidateSession(sessionID string) SessionAffinityInvalidationResult {
	res, _ := s.invalidateSessionWithBindingKeys(sessionID)
	return res
}

func (s *SessionAffinitySelector) invalidateSessionWithBindingKeys(sessionID string) (SessionAffinityInvalidationResult, []string) {
	if s == nil {
		return SessionAffinityInvalidationResult{}, nil
	}
	res := SessionAffinityInvalidationResult{Active: true}
	candidates := sessionAffinityCandidateIDs(sessionID)
	if len(candidates) == 0 {
		return res, nil
	}
	var verifiedIDs []string
	if s.cache != nil {
		cacheCandidates := make([]string, 0, len(candidates))
		for _, cand := range candidates {
			bounded := cliproxysession.BoundSessionIdentity(cand)
			if bounded != "" {
				cacheCandidates = append(cacheCandidates, bounded)
			}
		}
		res.CacheRemoved, verifiedIDs = s.cache.invalidateSessionsWithVerified(cacheCandidates)
	}
	if s.matcher != nil {
		lcpCandidates := make([]string, 0, len(candidates)*2)
		for _, cand := range candidates {
			lcpCandidates = append(lcpCandidates, cand)
			if bounded := cliproxysession.BoundSessionIdentity(cand); bounded != "" && bounded != cand {
				lcpCandidates = append(lcpCandidates, bounded)
			}
		}
		res.LCPRemoved = s.matcher.InvalidateSessions(lcpCandidates)
	}
	res.Removed = res.CacheRemoved + res.LCPRemoved
	return res, verifiedIDs
}

// ForgetAuth forwards permanent credential removal to the fallback selector so
// weighted round-robin accounting can prune deregistered credentials without
// disturbing credits of transiently excluded credentials.
func (s *SessionAffinitySelector) ForgetAuth(authID string) {
	s.ForgetAuthUpTo(authID, ^uint64(0), ^uint64(0))
}

// ForgetAuthUpTo forwards epoch-gated permanent credential removal to the fallback selector
// so delayed removals never evict a newly re-registered credential with the same ID.
func (s *SessionAffinitySelector) ForgetAuthUpTo(authID string, maxEpoch, maxGen uint64) {
	if s == nil || authID == "" {
		return
	}
	if epochForgetter, ok := s.fallback.(interface {
		ForgetAuthUpTo(string, uint64, uint64)
	}); ok && epochForgetter != nil {
		epochForgetter.ForgetAuthUpTo(authID, maxEpoch, maxGen)
		return
	}
	if forgetter, ok := s.fallback.(interface{ ForgetAuth(string) }); ok && forgetter != nil {
		forgetter.ForgetAuth(authID)
	}
}

// LookupAffinity observes the current session affinity binding without side effects.
// It never selects a credential, creates a binding, rebinds, or refreshes TTL.
// Optional authFilters allow callers (such as Manager) to exclude credentials that do not match the requested provider.
func (s *SessionAffinitySelector) LookupAffinity(provider, model, sessionID string, authFilters ...func(authID string) bool) (string, string) {
	if s == nil || s.cache == nil {
		return "", "unsupported"
	}
	provider = canonicalSchedulingProvider(provider)
	model = strings.TrimSpace(model)
	sessionID = strings.TrimSpace(sessionID)
	if provider == "" || model == "" || sessionID == "" {
		return "", "unbound"
	}

	var authFilter func(authID string) bool
	if len(authFilters) > 0 {
		authFilter = authFilters[0]
	}

	modelKey := canonicalModelKey(model)
	if modelKey == "" {
		modelKey = model
	}

	providers := []string{provider}
	if provider != "mixed" {
		providers = append(providers, "mixed")
	}

	candidates := sessionAffinityCandidateIDs(sessionID)

	foundAuths := make(map[string]struct{})
	var latestFound bool
	if canonicalSchedulingProvider(provider) == "antigravity" || provider == "mixed" {
		agProviders := map[string]struct{}{"antigravity": {}}
		for _, cand := range candidates {
			bounded := cliproxysession.BoundSessionIdentity(cand)
			if authID := s.cache.latestSessionAuth(bounded, agProviders); authID != "" {
				latestFound = true
				if authFilter == nil || authFilter(authID) {
					foundAuths[authID] = struct{}{}
				}
			}
		}
	}
	if !latestFound {
		for _, candProvider := range providers {
			for _, cand := range candidates {
				bounded := cliproxysession.BoundSessionIdentity(cand)
				key := sessionAffinityCacheKey(candProvider, bounded, modelKey, "")
				if authID, ok := s.cache.Get(key); ok && authID != "" && (authFilter == nil || authFilter(authID)) {
					foundAuths[authID] = struct{}{}
				}
			}
		}
	}

	if !latestFound && s.matcher != nil {
		for _, cand := range candidates {
			if authIDs, ns, ok := s.matcher.LookupSession(cand); ok && len(authIDs) > 0 {
				nsProvider, nsModel, _, okParse := parseLCPNamespace(ns)
				matchesNS := true
				if okParse {
					reqProvider := canonicalLCPProvider(provider)
					canonicalNSProvider := canonicalLCPProvider(nsProvider)
					if (provider != "mixed" && nsProvider != "mixed" && canonicalNSProvider != reqProvider) ||
						(modelKey != "" && nsModel != "*" && nsModel != modelKey) {
						matchesNS = false
					}
				}
				if matchesNS {
					for _, aID := range authIDs {
						if authFilter != nil && !authFilter(aID) {
							continue
						}
						foundAuths[aID] = struct{}{}
					}
				}
			}
		}
	}

	if len(foundAuths) == 0 {
		return "", "unbound"
	}
	if len(foundAuths) > 1 {
		return "", "ambiguous"
	}
	for authID := range foundAuths {
		return authID, "bound"
	}
	return "", "unbound"
}

// OnResult handles session affinity binding or release based on execution outcome.
func (s *SessionAffinitySelector) OnResult(res Result) {
	_, _ = s.onResultWithExplicitBinding(res)
}

func (s *SessionAffinitySelector) onResultWithExplicitBinding(res Result) (*explicitBindingCommitObservation, bool) {
	if s == nil || res.AuthID == "" {
		return nil, false
	}
	if isAntigravityKeepaliveResult(res) || isCountTokensResult(res) {
		return nil, false
	}

	explicitID, explicitFallbackID, explicitAliasIDs := extractExplicitSessionIDsWithAliases(res.Options.Headers, res.Options.OriginalRequest, res.Options.Metadata)
	if explicitID != "" {
		explicitID = cliproxysession.BoundSessionIdentity(explicitID)
		if explicitFallbackID != "" {
			explicitFallbackID = cliproxysession.BoundSessionIdentity(explicitFallbackID)
		}
	}
	ns := res.Provider
	if raw, ok := res.Options.Metadata[cliproxyexecutor.SessionAffinityProviderMetadataKey].(string); ok && raw != "" {
		ns = raw
	}
	nsModel := canonicalModelKey(res.Model)
	if raw, ok := res.Options.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey].(string); ok && raw != "" {
		nsModel = canonicalModelKey(raw)
	}

	if res.Error != nil && shouldSkipCredentialCooldown(res.Error) {
		// Request-scoped or caller-attributed failures are not evidence that the
		// selected credential is unhealthy, so preserve both explicit and LCP bindings.
		return nil, false
	}
	if !res.Success && (s.rebindNeverForModel(sessionAffinityResultModel(res)) || (s.rebindOnQuotaOnly && !shouldRebindSessionAffinityOnError(res.Error))) {
		// Under session-affinity-rebind-on: never (or quota on transient failures),
		// keep the session bound to its original credential.
		return nil, false
	}
	if !res.Success && isHomeLCPPreserveCrossAccountPinMetadata(res.Options.Metadata) {
		// Already cross-account bound on Antigravity: keep the binding intact
		// so upstream failures cannot trigger a second cross-account failover.
		return nil, false
	}

	// LCP bindings are independent from explicit harness bindings. A successful
	// extension is recorded as a new sequence while credential-attributed failures
	// only remove the exact sequence that was attempted.
	if explicitID == "" && s.matcher != nil {
		if namespace := s.lcpNamespaceForProvider(ns, nsModel, res.Options.Metadata); namespace != "" {
			type lcpNamespaceTarget struct {
				namespace  string
				generation uint64
			}
			var primaryGen uint64
			var mirrorGen uint64
			if res.Options.Metadata != nil {
				if gen, ok := res.Options.Metadata[cliproxyexecutor.LCPAccessGenerationMetadataKey].(uint64); ok {
					primaryGen = gen
				}
				if gen, ok := res.Options.Metadata[lcpAntigravityMirrorGenerationMetadataKey].(uint64); ok {
					mirrorGen = gen
				}
			}
			targets := []lcpNamespaceTarget{{namespace: namespace, generation: primaryGen}}
			lcpNSProvider := canonicalLCPProvider(ns)
			if lcpNSProvider == "mixed" || (s.hasPerModelRebindNever() && lcpNSProvider == "antigravity") {
				mirrorAG := canonicalSchedulingProvider(res.Provider) == "antigravity"
				if !mirrorAG && res.Options.Metadata != nil {
					mirrorAG, _ = res.Options.Metadata[lcpAntigravityMirrorMetadataKey].(bool)
				}
				if mirrorAG {
					if agNamespace := lcpAffinityNamespace("antigravity", nsModel, res.Options.Metadata); agNamespace != "" && agNamespace != namespace {
						targets = append(targets, lcpNamespaceTarget{namespace: agNamespace, generation: mirrorGen})
					}
				}
			}
			fingerprints, minPrefixLength := lcpFingerprintsFromMetadata(res.Options.Metadata)
			tailFingerprints, _ := res.Options.Metadata[cliproxyexecutor.LCPTailFingerprintsMetadataKey].([]string)
			envDigest, _ := res.Options.Metadata[cliproxyexecutor.LCPEnvironmentDigestMetadataKey].(string)
			if len(fingerprints) == 0 {
				turns := cliproxysession.ExtractCanonicalTurns(res.Options.SourceFormat, res.Options.OriginalRequest)
				fingerprints, minPrefixLength, tailFingerprints, envDigest = s.matcher.PrepareExt(turns)
			}
			if len(fingerprints) > 0 && minPrefixLength > 0 && minPrefixLength <= len(fingerprints) {
				lcpSessionID := sessionMetadataString(res.Options.Metadata, cliproxyexecutor.LCPAffinitySessionIDMetadataKey)
				if res.Success {
					skipTouch, _ := res.Options.Metadata[lcpSkipOnResultTouchMetadataKey].(bool)
					if !skipTouch {
						crossAcct := isCrossAccountFailoverMetadata(res.Options.Metadata)
						releaseGen, hasReleaseGen := res.Options.Metadata[lcpReleaseGenerationMetadataKey].(uint64)
						for _, target := range targets {
							var touched bool
							fence := target.generation
							if hasReleaseGen {
								fence = releaseGen
							}
							if hasReleaseGen || fence > 0 {
								touched = s.matcher.TouchFingerprintsWithSessionIDIfNotReleased(target.namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, res.AuthID, lcpSessionID, fence)
							} else {
								touched = s.matcher.TouchFingerprintsWithSessionID(target.namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength, res.AuthID, lcpSessionID)
							}
							if touched && crossAcct {
								s.matcher.MarkCrossAccountFingerprints(target.namespace, fingerprints)
								if lcpSessionID != "" {
									s.matcher.MarkCrossAccountSession(target.namespace, lcpSessionID)
								}
							}
						}
					}
				} else {
					for _, target := range targets {
						if target.generation == 0 {
							continue
						}
						s.matcher.RemoveFingerprintsBefore(target.namespace, fingerprints, res.AuthID, target.generation)
						if res.Options.Metadata != nil {
							isFork, _ := res.Options.Metadata[cliproxyexecutor.IsForkMetadataKey].(bool)
							if !isFork && lcpSessionID != "" {
								s.matcher.UnbindSessionBefore(target.namespace, lcpSessionID, res.AuthID, target.generation)
							}
						}
					}
				}
			}
		}
	}

	if s.cache == nil {
		return nil, false
	}
	if explicitID == "" && s.matcher != nil && res.Options.Metadata != nil {
		if _, isLCP := res.Options.Metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey]; isLCP {
			return nil, false
		}
	}
	primaryID, fallbackID := explicitID, explicitFallbackID
	if primaryID == "" {
		primaryID, fallbackID = extractSessionIDs(res.Options.Headers, res.Options.OriginalRequest, res.Options.Metadata)
	}
	if primaryID == "" && fallbackID == "" {
		return nil, false
	}
	if primaryID != "" {
		primaryID = cliproxysession.BoundSessionIdentity(primaryID)
	}
	if fallbackID != "" {
		fallbackID = cliproxysession.BoundSessionIdentity(fallbackID)
	}

	callerScope := sessionMetadataString(res.Options.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	cacheKey := sessionAffinityCacheKey(ns, primaryID, nsModel, callerScope)
	aliasIDs := make([]string, 0, len(explicitAliasIDs))
	aliasKeys := make([]string, 0, len(explicitAliasIDs))
	for _, rawAlias := range explicitAliasIDs {
		bounded := cliproxysession.BoundSessionIdentity(rawAlias)
		if bounded == "" || bounded == primaryID || bounded == fallbackID {
			continue
		}
		aliasIDs = mergeSessionAliases(aliasIDs, bounded)
		aliasKeys = mergeSessionAliases(aliasKeys, sessionAffinityCacheKey(ns, bounded, nsModel, callerScope))
	}
	isFork, _ := res.Options.Metadata[cliproxyexecutor.IsForkMetadataKey].(bool)
	var fallbackKey string
	if fallbackID != "" && fallbackID != primaryID && !isSubagentSession(primaryID, fallbackID) && !isFork {
		fallbackKey = sessionAffinityCacheKey(ns, fallbackID, nsModel, callerScope)
	}
	if res.Success {
		observedAt, expiresAt, touchEpoch, touchedCrossAccount, groupIdentities, servedByBound := s.cache.touchWithDetails(cacheKey, res.AuthID)
		for idx, aliasKey := range aliasKeys {
			aliasObs, aliasExp, aliasEpoch, aliasXA, aliasIdentities, touched := s.cache.touchWithDetails(aliasKey, res.AuthID)
			if touched && idx < len(aliasIDs) {
				aliasID := aliasIDs[idx]
				if cliproxysession.IsVerifiedAntigravityFNVAlias(primaryID, aliasID) ||
					cliproxysession.IsVerifiedAntigravityFNVAlias(aliasID, primaryID) {
					if !servedByBound {
						observedAt, expiresAt, touchEpoch = aliasObs, aliasExp, aliasEpoch
					}
					if aliasXA {
						touchedCrossAccount = true
					}
					groupIdentities = mergeSessionAliases(groupIdentities, aliasIdentities...)
					servedByBound = true
				}
			}
		}
		if fallbackKey != "" {
			if fbObs, fbExp, fbEpoch, fbXA, fbIdentities, fbTouched := s.cache.touchWithDetails(fallbackKey, res.AuthID); fbTouched {
				if !servedByBound {
					observedAt, expiresAt, touchEpoch = fbObs, fbExp, fbEpoch
				}
				if fbXA {
					touchedCrossAccount = true
				}
				groupIdentities = mergeSessionAliases(groupIdentities, fbIdentities...)
				servedByBound = true
			}
		}
		// A failover that left the binding on its own credential is not an account switch of the session.
		if servedByBound && isCrossAccountFailoverMetadata(res.Options.Metadata) {
			touchedCrossAccount = true
			markKeys := make([]string, 0, 2+len(aliasKeys))
			markKeys = append(markKeys, cacheKey)
			markSessionIDs := make([]string, 0, 1+len(aliasIDs))
			markSessionIDs = append(markSessionIDs, primaryID)
			for idx, aliasID := range aliasIDs {
				if cliproxysession.IsVerifiedAntigravityFNVAlias(primaryID, aliasID) ||
					cliproxysession.IsVerifiedAntigravityFNVAlias(aliasID, primaryID) {
					if idx < len(aliasKeys) {
						markKeys = append(markKeys, aliasKeys[idx])
					}
					markSessionIDs = append(markSessionIDs, aliasID)
				}
			}
			if fallbackKey != "" {
				markKeys = append(markKeys, fallbackKey)
			}
			s.cache.MarkCrossAccount(markKeys...)
			s.cache.MarkSessionCrossAccountForScopeAndAuth(callerScope, res.AuthID, markSessionIDs...)
		}
		if explicitID != "" && servedByBound && pinnedAuthIDFromMetadata(res.Options.Metadata) == "" {
			canonicalID := primaryID
			if metaCanonical := sessionMetadataString(res.Options.Metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey); metaCanonical != "" {
				canonicalID = cliproxysession.BoundSessionIdentity(metaCanonical)
			}
			bindingKey := ExplicitSessionBindingKey(callerScope, ns, nsModel, canonicalID)
			sessionKey := ExplicitSessionKey(canonicalID)
			if bindingKey != "" && sessionKey != "" {
				allAliasCandidates := make([]string, 0, 1+len(aliasIDs)+len(groupIdentities))
				if primaryID != canonicalID {
					allAliasCandidates = append(allAliasCandidates, primaryID)
				}
				allAliasCandidates = append(allAliasCandidates, aliasIDs...)
				allAliasCandidates = append(allAliasCandidates, groupIdentities...)
				guarded := make([]string, 0, 1+len(allAliasCandidates))
				guarded = append(guarded, canonicalID)
				guarded = append(guarded, allAliasCandidates...)
				return &explicitBindingCommitObservation{
					BindingKey:        bindingKey,
					SessionKey:        sessionKey,
					AliasSessionKeys:  verifiedAliasSessionKeys(canonicalID, allAliasCandidates),
					Provider:          canonicalSchedulingProvider(ns),
					Model:             nsModel,
					AuthID:            res.AuthID,
					AffinityTTL:       s.cache.TTL(),
					ObservedAt:        observedAt,
					ExpiresAt:         expiresAt,
					HostStartedAt:     s.hostStartedAt(),
					CrossAccount:      touchedCrossAccount,
					TouchEpoch:        touchEpoch,
					GuardedSessionIDs: guarded,
					CallerScope:       callerScope,
				}, true
			}
		}
		return nil, false
	}

	// Do not let a failure on the new credential restore an earlier owner.
	if explicitID != "" && canonicalSchedulingProvider(res.Provider) == "antigravity" && isCrossAccountFailoverMetadata(res.Options.Metadata) {
		return nil, false
	}
	s.cache.CompareAndDelete(cacheKey, res.AuthID)
	for _, aliasKey := range aliasKeys {
		s.cache.CompareAndDelete(aliasKey, res.AuthID)
	}
	if fallbackKey != "" {
		s.cache.CompareAndDelete(fallbackKey, res.AuthID)
	}
	return nil, false
}

// peekBoundAuthForRequest observes only real credential bindings.
func (s *SessionAffinitySelector) peekBoundAuthForRequest(providers []string, model string, opts cliproxyexecutor.Options) (string, bool) {
	authID, _ := s.peekRequestBinding(providers, model, opts)
	return authID, authID != ""
}

func (s *SessionAffinitySelector) boundAuthForRequest(providers []string, model string, opts cliproxyexecutor.Options) (string, bool) {
	return s.peekBoundAuthForRequest(providers, model, opts)
}

// peekRequestBinding does not mutate caches or request metadata. A pending
// binding is present but has no credential; strict callers must not treat it as
// permission to fall back to an unbound pool.
func (s *SessionAffinitySelector) peekRequestBinding(providers []string, model string, opts cliproxyexecutor.Options) (string, bool) {
	if s == nil {
		return "", false
	}
	modelKey := canonicalModelKey(model)
	callerScope := sessionMetadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	candidateProviders := make([]string, 0, len(providers)+1)
	candidateProviders = append(candidateProviders, "mixed")
	for _, p := range providers {
		p = strings.TrimSpace(p)
		if p != "" && p != "mixed" {
			candidateProviders = append(candidateProviders, p)
		}
	}
	credential := func(authID string) string {
		if isRealHomeBoundAuthID(authID) {
			return authID
		}
		return ""
	}

	info, _ := cliproxysession.ExtractSessionInfo(opts.Headers, opts.OriginalRequest, opts.Metadata)
	primaryID, fallbackID, aliases := explicitSessionIDsFromInfo(info, opts.OriginalRequest)
	if primaryID == "" && s.matcher != nil {
		turns := cliproxysession.ExtractCanonicalTurns(opts.SourceFormat, opts.OriginalRequest)
		fingerprints, minPrefixLength, tailFingerprints, envDigest := s.matcher.PrepareExt(turns)
		if len(fingerprints) > 0 && minPrefixLength > 0 && minPrefixLength <= len(fingerprints) {
			for _, provider := range candidateProviders {
				if namespace := s.lcpNamespaceForProvider(provider, model, opts.Metadata); namespace != "" {
					match, ok := s.matcher.PeekFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength)
					if ok && !match.IsFork && match.AuthID != "" {
						return credential(match.AuthID), true
					}
				}
			}
			if s.hasPerModelRebindNever() && hasAntigravityProvider(providers) {
				if agNamespace := lcpAffinityNamespace("antigravity", model, opts.Metadata); agNamespace != "" {
					match, ok := s.matcher.PeekFingerprintsWithContext(agNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength)
					if ok && !match.IsFork && match.AuthID != "" {
						return credential(match.AuthID), true
					}
				}
			}
		}
	}

	if s.cache == nil {
		return "", false
	}
	if primaryID == "" {
		primaryID, fallbackID = extractImplicitSessionIDs(opts.OriginalRequest, opts.Metadata)
	}
	primaryID = cliproxysession.BoundSessionIdentity(primaryID)
	fallbackID = cliproxysession.BoundSessionIdentity(fallbackID)
	var agProviders map[string]struct{}
	if hasAntigravityProvider(providers) {
		agProviders = map[string]struct{}{"antigravity": {}}
	}
	preferExactModel := s.hasPerModelRebindNever()
	checkID := func(id string) (string, bool) {
		if id == "" {
			return "", false
		}
		if preferExactModel {
			for _, provider := range candidateProviders {
				if _, _, authID, _, ok := s.cache.PeekWithBinding(sessionAffinityCacheKey(provider, id, modelKey, callerScope)); ok && authID != "" {
					return credential(authID), true
				}
			}
		}
		if authID := s.cache.latestSessionAuth(id, agProviders, callerScope); authID != "" {
			return credential(authID), true
		}
		if !preferExactModel {
			for _, provider := range candidateProviders {
				if _, _, authID, _, ok := s.cache.PeekWithBinding(sessionAffinityCacheKey(provider, id, modelKey, callerScope)); ok && authID != "" {
					return credential(authID), true
				}
			}
		}
		return "", false
	}
	if authID, present := checkID(primaryID); present {
		return authID, true
	}
	for _, alias := range aliases {
		alias = cliproxysession.BoundSessionIdentity(alias)
		if alias == primaryID || alias == fallbackID {
			continue
		}
		if authID, present := checkID(alias); present {
			return authID, true
		}
	}
	isFork, _ := opts.Metadata[cliproxyexecutor.IsForkMetadataKey].(bool)
	if !isFork && !info.IsFork && fallbackID != primaryID && (!isSubagentSession(primaryID, fallbackID) || s.subagentAffinity) {
		return checkID(fallbackID)
	}
	return "", false
}

// nonRebindableBoundAuthForRequest returns the bound credential ID when session
// affinity forbids failing over this request to any other credential (rebind-on
// never, Antigravity keepalive, or a prior Antigravity cross-account failover).
// Strictly read-only: does not mutate caches, matchers, or request metadata.
func (s *SessionAffinitySelector) nonRebindableBoundAuthForRequest(provider string, auths []*Auth, model string, opts cliproxyexecutor.Options) (string, bool) {
	if s == nil {
		return "", false
	}
	rebindNever := s.rebindNeverForModel(model)
	isKeepalive := isAntigravityPromptCacheKeepalive(provider, auths, opts)
	agProviders, isAG := antigravityAffinityProviders(provider, auths)
	if !rebindNever && !isKeepalive && !isAG {
		return "", false
	}
	modelKey := canonicalModelKey(model)
	callerScope := sessionMetadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	candidateProviders := make([]string, 0, 3)
	if p := strings.TrimSpace(provider); p != "" {
		candidateProviders = append(candidateProviders, p)
	}
	if !slices.Contains(candidateProviders, "mixed") {
		candidateProviders = append(candidateProviders, "mixed")
	}
	if isAG && !slices.Contains(candidateProviders, "antigravity") {
		candidateProviders = append(candidateProviders, "antigravity")
	}
	credential := func(authID string) (string, bool) {
		if isRealHomeBoundAuthID(authID) {
			return authID, true
		}
		return "", false
	}

	preferExactModel := s.hasPerModelRebindNever()
	info, _ := cliproxysession.ExtractSessionInfo(opts.Headers, opts.OriginalRequest, opts.Metadata)
	primaryID, fallbackID, aliases := explicitSessionIDsFromInfo(info, opts.OriginalRequest)
	if primaryID == "" && s.matcher != nil && (rebindNever || isKeepalive) {
		turns := cliproxysession.ExtractCanonicalTurns(opts.SourceFormat, opts.OriginalRequest)
		if len(turns) > 0 {
			fingerprints, minPrefixLength, tailFingerprints, envDigest := s.matcher.PrepareExt(turns)
			if len(fingerprints) > 0 && minPrefixLength > 0 && minPrefixLength <= len(fingerprints) {
				if isKeepalive {
					lcpProvider := effectiveLCPProvider(provider, auths)
					if namespace := s.lcpNamespaceForProvider(lcpProvider, model, opts.Metadata); namespace != "" {
						var agNamespace string
						if lcpProvider == "mixed" || (preferExactModel && lcpProvider == "antigravity") {
							if isAG || isAntigravityKeepaliveMarked(opts.Metadata) {
								if ns := lcpAffinityNamespace("antigravity", model, opts.Metadata); ns != "" && ns != namespace {
									agNamespace = ns
								}
							}
						}
						matchedNamespace := namespace
						match, ok := s.matcher.PeekFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength)
						if agNamespace != "" && (!preferExactModel || !ok) {
							if agMatch, okAG := s.matcher.PeekFingerprintsWithContext(agNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength); okAG {
								if !ok || (!preferExactModel && preferAntigravityLCPMatch(match, agMatch)) {
									match, ok = agMatch, true
									matchedNamespace = agNamespace
								}
							}
						}
						if ok {
							keepaliveSessionID := strings.TrimSpace(match.BoundSessionID)
							if keepaliveSessionID == "" {
								if match.IsFork && strings.TrimSpace(match.ParentSessionID) != "" {
									keepaliveSessionID = strings.TrimSpace(match.ParentSessionID)
								} else {
									keepaliveSessionID = strings.TrimSpace(match.SessionID)
								}
							}
							var (
								latestBinding cliproxysession.MerkleSessionBinding
								okLatest      bool
							)
							if preferExactModel && matchedNamespace != "" {
								latestBinding, okLatest = s.matcher.PeekLatestSessionBindingInNamespace(matchedNamespace, keepaliveSessionID)
							} else {
								latestBinding, okLatest = s.matcher.PeekLatestSessionBinding(keepaliveSessionID)
							}
							if latestBinding.Ambiguous || !okLatest {
								return "", false
							}
							return credential(strings.TrimSpace(latestBinding.AuthID))
						}
					}
				} else {
					for _, candidateProvider := range candidateProviders {
						if namespace := s.lcpNamespaceForProvider(candidateProvider, model, opts.Metadata); namespace != "" {
							match, ok := s.matcher.PeekFingerprintsWithContext(namespace, fingerprints, tailFingerprints, envDigest, minPrefixLength)
							if ok && !match.IsFork && match.AuthID != "" {
								return credential(match.AuthID)
							}
						}
					}
					if preferExactModel && isAG {
						if agNamespace := lcpAffinityNamespace("antigravity", model, opts.Metadata); agNamespace != "" {
							match, ok := s.matcher.PeekFingerprintsWithContext(agNamespace, fingerprints, tailFingerprints, envDigest, minPrefixLength)
							if ok && !match.IsFork && match.AuthID != "" {
								return credential(match.AuthID)
							}
						}
					}
				}
			}
		}
	}

	if s.cache == nil {
		return "", false
	}
	if primaryID == "" {
		primaryID, fallbackID = extractImplicitSessionIDs(opts.OriginalRequest, opts.Metadata)
	}
	primaryID = cliproxysession.BoundSessionIdentity(primaryID)
	fallbackID = cliproxysession.BoundSessionIdentity(fallbackID)

	boundAliasIDs := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		alias = cliproxysession.BoundSessionIdentity(alias)
		if alias == "" || alias == primaryID || alias == fallbackID {
			continue
		}
		boundAliasIDs = append(boundAliasIDs, alias)
	}

	checkExplicit := func(id string, isAlias bool) (string, bool, bool) {
		if id == "" {
			return "", false, false
		}
		for _, candidateProvider := range candidateProviders {
			key := sessionAffinityCacheKey(candidateProvider, id, modelKey, callerScope)
			matchedSessionID, matchedAliases, authID, boundProvider, crossAccount, ok := s.explicitAffinityBinding(id, key, callerScope, agProviders, false, preferExactModel)
			if !ok || authID == "" {
				continue
			}
			if rebindNever || isKeepalive {
				cred, okCred := credential(authID)
				return cred, okCred, true
			}
			aliasOnly := false
			if isAlias && primaryID != "" {
				if isAliasAffinityOnlyMatch(false, matchedSessionID, primaryID) {
					aliasOnly = true
					crossAccount = s.ownSessionCrossAccountHistory(primaryID, boundAliasIDs, authID, provider, auths, agProviders, callerScope)
				}
			} else if primaryID != "" && slices.Contains(matchedAliases, primaryID) {
				if isAliasAffinityOnlyMatch(false, matchedSessionID, primaryID) {
					crossAccount = s.ownSessionCrossAccountHistory(primaryID, boundAliasIDs, authID, provider, auths, agProviders, callerScope)
				}
			}
			if isAG && crossAccount && !aliasOnly && isAntigravityBindingProvider(boundProvider) {
				cred, okCred := credential(authID)
				return cred, okCred, true
			}
			return "", false, true
		}
		return "", false, false
	}

	if authID, forbidsFailover, found := checkExplicit(primaryID, false); found {
		return authID, forbidsFailover
	}
	for _, alias := range boundAliasIDs {
		if authID, forbidsFailover, found := checkExplicit(alias, true); found {
			return authID, forbidsFailover
		}
	}
	isFork, _ := opts.Metadata[cliproxyexecutor.IsForkMetadataKey].(bool)
	if !isFork && !info.IsFork && fallbackID != "" && fallbackID != primaryID && !isSubagentSession(primaryID, fallbackID) {
		for _, candidateProvider := range candidateProviders {
			key := sessionAffinityCacheKey(candidateProvider, fallbackID, modelKey, callerScope)
			var (
				authID               string
				boundProvider        string
				fallbackXA           bool
				fallbackAffinityOnly bool
				ok                   bool
			)
			if preferExactModel {
				authID, boundProvider, fallbackXA, fallbackAffinityOnly, ok = s.cache.peekWithAffinityOnlyProvider(key, fallbackID)
			}
			if !ok && isAG {
				_, _, authID, boundProvider, fallbackXA, ok = s.cache.latestSessionBindingWithProvider(fallbackID, agProviders, callerScope)
				fallbackAffinityOnly = false
			}
			if !ok && !preferExactModel {
				authID, boundProvider, fallbackXA, fallbackAffinityOnly, ok = s.cache.peekWithAffinityOnlyProvider(key, fallbackID)
			}
			if !ok || authID == "" {
				continue
			}
			if rebindNever || isKeepalive {
				return credential(authID)
			}
			if isAG && fallbackXA && !fallbackAffinityOnly && isAntigravityBindingProvider(boundProvider) {
				return credential(authID)
			}
			return "", false
		}
	}
	return "", false
}

// isGuardianRequest deliberately matches the header, not the configurable review model.
func isGuardianRequest(headers http.Header) bool {
	for key, values := range headers {
		if strings.EqualFold(key, "X-Openai-Subagent") && len(values) > 0 {
			return strings.EqualFold(strings.TrimSpace(values[0]), "guardian")
		}
	}
	return false
}

// normalizedSessionCandidate validates an explicit client-provided session signal.
// It keeps opaque printable IDs intact while rejecting values that are unsafe or
// implausibly large for routing keys and logs.
func normalizedSessionCandidate(raw string) string {
	return cliproxysession.NormalizeExplicitID(raw)
}

func isSubagentSession(primaryID, fallbackID string) bool {
	if strings.Contains(primaryID, ":agent:") {
		return true
	}
	if fallbackID == "" || primaryID == "" || primaryID == fallbackID {
		return false
	}
	return isHierarchyParent(primaryID, fallbackID)
}

// CanonicalSessionID resolves the single authoritative session identity from request options and metadata.
func CanonicalSessionID(headers http.Header, payload []byte, metadata map[string]any) string {
	if explicitID, _ := extractExplicitSessionIDs(headers, payload, metadata); explicitID != "" {
		return cliproxysession.BoundSessionIdentity(explicitID)
	}
	if metadata != nil {
		if canonicalID, ok := metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey].(string); ok && strings.TrimSpace(canonicalID) != "" {
			return cliproxysession.BoundSessionIdentity(strings.TrimSpace(canonicalID))
		}
		if lcpID, ok := metadata[cliproxyexecutor.LCPAffinitySessionIDMetadataKey].(string); ok && strings.TrimSpace(lcpID) != "" {
			return cliproxysession.BoundSessionIdentity(strings.TrimSpace(lcpID))
		}
	}
	return cliproxysession.BoundSessionIdentity(ExtractSessionID(headers, payload, metadata))
}

// ExtractSessionID extracts a session identifier from explicit client signals,
// then falls back to execution metadata, derived identity, and message history.
// Priority order:
//  1. X-Claude-Code-Session-Id
//  2. Claude Code metadata.user_id session
//  3. Session-Id / Session_id (Codex and compatible clients)
//  4. X-Session-ID
//  5. X-Session-Affinity (OpenCode)
//  6. X-Client-Request-Id (pi Responses)
//  7. session_id / sessionId
//  8. prompt_cache_key, with conversation / conversation.id as an alias
//  9. metadata.user_id and conversation_id legacy body fields
//  10. explicit execution session metadata
//  11. stable context-derived session identity
//  12. stable hash from initial message content
func ExtractSessionID(headers http.Header, payload []byte, metadata map[string]any) string {
	primary, _ := extractSessionIDs(headers, payload, metadata)
	return primary
}

// ExtractSessionIDs returns both the primary and fallback session identifiers
// extracted from headers, payload, and metadata.
func ExtractSessionIDs(headers http.Header, payload []byte, metadata map[string]any) (string, string) {
	return extractSessionIDs(headers, payload, metadata)
}

func extractConversationAlias(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	conversation := root.Get("conversation")
	if !conversation.Exists() {
		req := root.Get("request")
		if req.Exists() && !root.Get("contents").Exists() {
			conversation = req.Get("conversation")
		}
	}
	if sid := normalizedSessionCandidate(conversation.Get("id").String()); sid != "" {
		return "conv:" + sid
	} else if conversation.Type == ojson.String {
		if sid := normalizedSessionCandidate(conversation.String()); sid != "" {
			return "conv:" + sid
		}
	}
	return ""
}

// extractExplicitSessionIDs returns only client- or execution-provided identities.
// LCP fallback must run after this function so explicit harness sessions remain authoritative.
func extractExplicitSessionIDs(headers http.Header, payload []byte, metadata map[string]any) (string, string) {
	primary, fallback, _ := extractExplicitSessionIDsWithAliases(headers, payload, metadata)
	return primary, fallback
}

func extractExplicitSessionIDsWithAliases(headers http.Header, payload []byte, metadata map[string]any) (string, string, []string) {
	info, ok := cliproxysession.ExtractSessionInfo(headers, payload, metadata)
	if !ok || info.ClientType == "lcp" {
		return "", "", nil
	}
	if metadata != nil {
		if info.IsFork {
			metadata[cliproxyexecutor.IsForkMetadataKey] = true
		}
		if info.ParentSessionID != "" {
			metadata[cliproxyexecutor.ParentSessionIDMetadataKey] = info.ParentSessionID
		}
	}
	return explicitSessionIDsFromInfo(info, payload)
}

func explicitSessionIDsFromInfo(info cliproxysession.SessionInfo, payload []byte) (string, string, []string) {
	if info.SessionID == "" || info.ClientType == "lcp" {
		return "", "", nil
	}
	fallback := info.ParentSessionID
	if fallback == "" && strings.HasPrefix(info.SessionID, "pck:") && len(payload) > 0 {
		fallback = extractConversationAlias(payload)
	}
	return info.SessionID, fallback, info.AliasSessionIDs
}

// extractSessionIDs returns (primaryID, fallbackID) for session affinity.
// fallbackID preserves an earlier binding when a stronger body identifier appears
// later, and lets callers bind both identifiers when both are present.
func extractSessionIDs(headers http.Header, payload []byte, metadata map[string]any) (string, string) {
	if primaryID, fallbackID := extractExplicitSessionIDs(headers, payload, metadata); primaryID != "" {
		return primaryID, fallbackID
	}
	return extractImplicitSessionIDs(payload, metadata)
}

func extractImplicitSessionIDs(payload []byte, metadata map[string]any) (string, string) {
	if derivedID := normalizedSessionCandidate(cliproxysession.DerivedID(metadata)); derivedID != "" {
		return "derived:" + derivedID, ""
	}
	if len(payload) == 0 {
		return "", ""
	}
	return extractMessageHashIDs(payload)
}

func extractMessageHashIDs(payload []byte) (primaryID, fallbackID string) {
	var systemPrompt, firstUserMsg, firstAssistantMsg string

	// OpenAI/Claude messages format
	messages := ojson.GetBytesNoCopy(payload, "messages")
	if messages.Exists() && messages.IsArray() {
		messages.ForEach(func(_, msg ojson.Result) bool {
			role := msg.Get("role").String()
			content := extractMessageContent(msg.Get("content"))
			if content == "" {
				return true
			}

			switch role {
			case "system":
				if systemPrompt == "" {
					systemPrompt = truncateString(content, 100)
				}
			case "user":
				if firstUserMsg == "" {
					firstUserMsg = truncateString(content, 100)
				}
			case "assistant":
				if firstAssistantMsg == "" {
					firstAssistantMsg = truncateString(content, 100)
				}
			}

			if systemPrompt != "" && firstUserMsg != "" && firstAssistantMsg != "" {
				return false
			}
			return true
		})
	}

	// Claude API: top-level "system" field (array or string)
	if systemPrompt == "" {
		topSystem := ojson.GetBytesNoCopy(payload, "system")
		if topSystem.Exists() {
			if topSystem.IsArray() {
				topSystem.ForEach(func(_, part ojson.Result) bool {
					if text := part.Get("text").String(); text != "" && systemPrompt == "" {
						systemPrompt = truncateString(text, 100)
						return false
					}
					return true
				})
			} else if topSystem.Type == ojson.String {
				systemPrompt = truncateString(topSystem.String(), 100)
			}
		}
	}

	// Gemini format (flat or v1internal request envelope)
	if systemPrompt == "" && firstUserMsg == "" {
		root := util.ParseGJSONBytesNoCopy(payload)
		geminiRoot := root
		unwrapped := false
		if !geminiRoot.Get("contents").IsArray() {
			if req := geminiRoot.Get("request"); req.Exists() && req.IsObject() {
				geminiRoot = req
				unwrapped = true
			}
		}

		contents := geminiRoot.Get("contents")
		if contents.Exists() && contents.IsArray() {
			if unwrapped {
				systemPrompt = extractGeminiSystemPrompt(geminiRoot, root)
			} else {
				systemPrompt = extractGeminiSystemPrompt(geminiRoot)
			}

			contents.ForEach(func(_, msg ojson.Result) bool {
				role := strings.TrimSpace(msg.Get("role").String())
				msg.Get("parts").ForEach(func(_, part ojson.Result) bool {
					if part.Get("thought").Type == ojson.True && part.Get("thought").Bool() {
						return true
					}
					text := part.Get("text").String()
					if text == "" {
						return true
					}
					switch role {
					case "", "user":
						if firstUserMsg == "" {
							firstUserMsg = truncateString(text, 100)
						}
					case "model":
						if firstAssistantMsg == "" {
							firstAssistantMsg = truncateString(text, 100)
						}
					}
					return false
				})
				if firstUserMsg != "" && firstAssistantMsg != "" {
					return false
				}
				return true
			})
		}
	}

	// OpenAI Responses API format (v1/responses)
	if systemPrompt == "" && firstUserMsg == "" {
		if instr := ojson.GetBytesNoCopy(payload, "instructions").String(); instr != "" {
			systemPrompt = truncateString(instr, 100)
		}

		input := ojson.GetBytesNoCopy(payload, "input")
		if input.Exists() && input.IsArray() {
			input.ForEach(func(_, item ojson.Result) bool {
				itemType := item.Get("type").String()
				if itemType == "reasoning" {
					return true
				}
				// Skip non-message typed items (function_call, function_call_output, etc.)
				// but allow items with no type that have a role (inline message format).
				if itemType != "" && itemType != "message" {
					return true
				}

				role := item.Get("role").String()
				if itemType == "" && role == "" {
					return true
				}

				// Handle both string content and array content (multimodal).
				content := item.Get("content")
				var text string
				if content.Type == ojson.String {
					text = content.String()
				} else {
					text = extractResponsesAPIContent(content)
				}
				if text == "" {
					return true
				}

				switch role {
				case "developer", "system":
					if systemPrompt == "" {
						systemPrompt = truncateString(text, 100)
					}
				case "user":
					if firstUserMsg == "" {
						firstUserMsg = truncateString(text, 100)
					}
				case "assistant":
					if firstAssistantMsg == "" {
						firstAssistantMsg = truncateString(text, 100)
					}
				}

				if firstUserMsg != "" && firstAssistantMsg != "" {
					return false
				}
				return true
			})
		}
	}

	if firstUserMsg == "" {
		return "", ""
	}

	shortHash := computeSessionHash(systemPrompt, firstUserMsg, "")
	if firstAssistantMsg == "" {
		return shortHash, ""
	}

	fullHash := computeSessionHash(systemPrompt, firstUserMsg, firstAssistantMsg)
	return fullHash, shortHash
}

func computeSessionHash(systemPrompt, userMsg, assistantMsg string) string {
	h := fnv.New64a()
	if systemPrompt != "" {
		h.Write([]byte("sys:" + systemPrompt + "\n"))
	}
	if userMsg != "" {
		h.Write([]byte("usr:" + userMsg + "\n"))
	}
	if assistantMsg != "" {
		h.Write([]byte("ast:" + assistantMsg + "\n"))
	}
	return fmt.Sprintf("msg:%016x", h.Sum64())
}

func extractGeminiSystemPrompt(roots ...ojson.Result) string {
	for _, root := range roots {
		if !root.Exists() {
			continue
		}
		for _, key := range []string{"systemInstruction", "system_instruction"} {
			sysInstr := root.Get(key)
			if !sysInstr.Exists() || sysInstr.Type == ojson.Null {
				continue
			}
			if sysInstr.Type == ojson.String {
				if text := sysInstr.String(); text != "" {
					return truncateString(text, 100)
				}
				continue
			}
			sysParts := sysInstr.Get("parts")
			if !sysParts.Exists() || !sysParts.IsArray() {
				continue
			}
			var prompt string
			sysParts.ForEach(func(_, part ojson.Result) bool {
				if part.Get("thought").Type == ojson.True && part.Get("thought").Bool() {
					return true
				}
				if text := part.Get("text").String(); text != "" {
					prompt = truncateString(text, 100)
					return false
				}
				return true
			})
			if prompt != "" {
				return prompt
			}
		}
	}
	return ""
}

func truncateString(s string, maxLen int) string {
	if len(s) > maxLen {
		return s[:maxLen]
	}
	return s
}

// extractMessageContent extracts text content from a message content field.
// Handles both string content and array content (multimodal messages).
// For array content, extracts text from all text-type elements.
func extractMessageContent(content ojson.Result) string {
	// String content: "Hello world"
	if content.Type == ojson.String {
		return content.String()
	}

	// Array content: [{"type":"text","text":"Hello"},{"type":"image",...}]
	if content.IsArray() {
		var texts []string
		content.ForEach(func(_, part ojson.Result) bool {
			// Handle Claude format: {"type":"text","text":"content"}
			if part.Get("type").String() == "text" {
				if text := part.Get("text").String(); text != "" {
					texts = append(texts, text)
				}
			}
			// Handle OpenAI format: {"type":"text","text":"content"}
			// Same structure as Claude, already handled above
			return true
		})
		if len(texts) > 0 {
			return strings.Join(texts, " ")
		}
	}

	return ""
}

func extractResponsesAPIContent(content ojson.Result) string {
	if !content.IsArray() {
		return ""
	}
	var texts []string
	content.ForEach(func(_, part ojson.Result) bool {
		partType := part.Get("type").String()
		if partType == "input_text" || partType == "output_text" || partType == "text" {
			if text := part.Get("text").String(); text != "" {
				texts = append(texts, text)
			}
		}
		return true
	})
	if len(texts) > 0 {
		return strings.Join(texts, " ")
	}
	return ""
}

// extractSessionID is kept for backward compatibility.
// Deprecated: Use ExtractSessionID instead.
func extractSessionID(payload []byte) string {
	return ExtractSessionID(nil, payload, nil)
}

// ModelAvailability reports the same selection decision used by the standalone
// scheduler, including the reason and effective deadline for an excluded key.
func ModelAvailability(auth *Auth, model string, now time.Time) (blocked bool, reason string, next time.Time) {
	blocked, kind, next := isAuthBlockedForModel(auth, model, now)
	switch kind {
	case blockReasonCooldown:
		reason = "cooldown"
	case blockReasonDisabled:
		reason = "disabled"
	case blockReasonOther:
		reason = "other"
	}
	return
}

// RebindForFailure reports whether a quota-only session binding can move after this error.
func RebindForFailure(err *Error) bool { return shouldRebindSessionAffinityOnError(err) }

// Mode resolves the global rebind policy and the per-model override.
func (models SessionRebindModels) Mode(global, model string) string {
	if _, ok := models.models[canonicalModelLookupKey(model)]; ok {
		return SessionAffinityRebindOnNever
	}
	return normalizeSessionAffinityRebindOn(global)
}

// SessionQuotaBlocked reports whether a quota-only binding can be reassigned.
func SessionQuotaBlocked(auth *Auth, model string, now time.Time) bool {
	return isAuthBlockedByQuotaOrAuthForModel(auth, model, now)
}

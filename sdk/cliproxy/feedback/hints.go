package feedback

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// CodexUsageLimitMaxCooldown bounds a usage-limit cooldown so a secondary
// window cannot stall credential recovery for multiple days.
const CodexUsageLimitMaxCooldown = 6 * time.Hour

// CodexUsageLimitHints applies the shared Codex usage-limit cooldown policy.
// An absolute reset is preferred while it remains within the cap. Longer
// resets are represented by the capped relative delay.
func CodexUsageLimitHints(now time.Time, resetAt *time.Time, relative *time.Duration) (*time.Duration, *time.Time) {
	if resetAt != nil && resetAt.After(now) {
		delay := resetAt.Sub(now)
		if delay <= CodexUsageLimitMaxCooldown {
			return &delay, resetAt
		}
		capped := CodexUsageLimitMaxCooldown
		return &capped, nil
	}
	if relative != nil && *relative > 0 {
		delay := *relative
		if delay > CodexUsageLimitMaxCooldown {
			delay = CodexUsageLimitMaxCooldown
		}
		return &delay, nil
	}
	return nil, resetAt
}

// FailureRetryHints prefers the executor's measured delay, including an explicit zero.
// Providers may instead supply an absolute reset in their upstream response.
func FailureRetryHints(provider string, failure usage.Failure) (*time.Duration, *time.Time) {
	if delay := failure.RetryAfter; delay != nil && *delay >= 0 {
		return delay, nil
	}
	return retryHints(provider, failure.Body, failure.StatusCode)
}

// retryHints extracts absolute and relative reset hints from an upstream quota response.
func retryHints(provider, body string, statusCode int) (*time.Duration, *time.Time) {
	if statusCode != http.StatusTooManyRequests || !ojson.Valid(body) {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "antigravity":
		details := ojson.Get(body, "error.details")
		if !details.Exists() || !details.IsArray() {
			return nil, nil
		}

		var retryAfter *time.Duration
		var resetAt *time.Time
		for _, detail := range details.Array() {
			switch detail.Get("@type").String() {
			case "type.googleapis.com/google.rpc.RetryInfo":
				if retryAfter == nil {
					retryAfter = parseDurationPointer(detail.Get("retryDelay").String())
				}
			case "type.googleapis.com/google.rpc.ErrorInfo":
				if resetAt == nil {
					value := strings.TrimSpace(detail.Get("metadata.quotaResetTimeStamp").String())
					if value != "" {
						parsedResetAt, errParse := time.Parse(time.RFC3339Nano, value)
						if errParse == nil {
							parsedResetAt = parsedResetAt.UTC()
							resetAt = &parsedResetAt
						}
					}
				}
			}
		}
		return retryAfter, resetAt
	case "codex":
		error := ojson.Get(body, "error")
		if !strings.EqualFold(strings.TrimSpace(error.Get("type").String()), "usage_limit_reached") &&
			!strings.EqualFold(strings.TrimSpace(error.Get("code").String()), "usage_limit_reached") {
			return nil, nil
		}
		var resetAt *time.Time
		if seconds, ok := parseUsageHintSeconds(ojson.Get(body, "error.resets_at")); ok {
			parsedResetAt := time.Unix(seconds, 0).UTC()
			resetAt = &parsedResetAt
		}
		var retryAfter *time.Duration
		if seconds, ok := parseUsageHintSeconds(ojson.Get(body, "error.resets_in_seconds")); ok {
			duration := time.Duration(seconds) * time.Second
			retryAfter = &duration
		}
		return CodexUsageLimitHints(time.Now(), resetAt, retryAfter)
	default:
		return nil, nil
	}
}

func parseUsageHintSeconds(value ojson.Result) (int64, bool) {
	if value.Type != ojson.Number {
		return 0, false
	}
	seconds, errParse := strconv.ParseInt(value.Raw, 10, 64)
	const maxSeconds = int64(1<<63-1) / int64(time.Second)
	if errParse != nil || seconds <= 0 || seconds > maxSeconds {
		return 0, false
	}
	return seconds, true
}

func parseDurationPointer(value string) *time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	duration, errParse := time.ParseDuration(value)
	if errParse != nil || duration <= 0 {
		return nil
	}
	return &duration
}

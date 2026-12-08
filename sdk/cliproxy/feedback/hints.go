package feedback

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// MaxRetryDelay bounds deadlines accepted from an upstream provider or persisted report.
const MaxRetryDelay = 60 * 24 * time.Hour

// FailureRetryHints prefers the executor's measured delay, including an explicit zero.
// Providers may instead supply an absolute reset in their upstream response.
func FailureRetryHints(provider string, failure usage.Failure) (*time.Duration, *time.Time) {
	if delay := failure.RetryAfter; delay != nil && *delay >= 0 && *delay <= MaxRetryDelay {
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
		if strings.TrimSpace(ojson.Get(body, "error.type").String()) != "usage_limit_reached" {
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
		return retryAfter, resetAt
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

// RetryDelay bounds provider-supplied recovery times and resolves an absolute reset
// against the observation time, so replay reconstructs the same deadline.
func RetryDelay(provider string, retryAfter *time.Duration, resetAt *time.Time, observed time.Time) *time.Duration {
	if resetAt != nil && (strings.EqualFold(strings.TrimSpace(provider), "codex") || strings.EqualFold(strings.TrimSpace(provider), "antigravity")) {
		if delay := resetAt.Sub(observed); delay > 0 && delay <= MaxRetryDelay {
			return &delay
		}
	}
	if retryAfter != nil && *retryAfter >= 0 && *retryAfter <= MaxRetryDelay {
		return retryAfter
	}
	return nil
}

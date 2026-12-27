package opencode

import (
	"bytes"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

const (
	// ZenUsagePath is the OpenCode Zen Go usage endpoint path.
	ZenUsagePath = "/zen/go/v1/usage"
	// GoUsagePath is the alternate OpenCode Go usage endpoint path.
	GoUsagePath = "/inference/go/v1/usage"
	// BudgetsPathSuffix is appended to the console server path for policy budgets.
	BudgetsPathSuffix = "/api/policies/current-budgets"
)

// IsUsageAPICallPath reports whether targetPath is an OpenCode usage endpoint path.
func IsUsageAPICallPath(targetPath string) bool {
	canonical, ok := canonicalizeAPIPath(targetPath)
	if !ok {
		return false
	}
	return canonical == ZenUsagePath || canonical == GoUsagePath
}

// AllowedAPICallPath reports whether targetPath is an allowlisted OpenCode management path.
func AllowedAPICallPath(serverPath, targetPath string) bool {
	canonical, ok := canonicalizeAPIPath(targetPath)
	if !ok {
		return false
	}
	if canonical == ZenUsagePath || canonical == GoUsagePath {
		return true
	}
	base := ""
	if trimmed := strings.TrimSpace(serverPath); trimmed != "" && trimmed != "/" {
		clean, okClean := canonicalizeAPIPath(trimmed)
		if !okClean {
			return false
		}
		base = clean
		if base == "/" {
			base = ""
		}
	}
	budgetPath := base + BudgetsPathSuffix
	if budgetPath == "" {
		return false
	}
	return canonical == budgetPath
}

func canonicalizeAPIPath(raw string) (string, bool) {
	if raw == "" || len(raw) > 2048 {
		return "", false
	}
	if strings.ContainsAny(raw, "\\\r\n\t\x00") {
		return "", false
	}
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return "", false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed == nil || parsed.Scheme != "" || parsed.Host != "" || parsed.Opaque != "" || parsed.RawPath != "" || parsed.Fragment != "" || parsed.User != nil {
		return "", false
	}
	decoded := parsed.Path
	if decoded == "" || !strings.HasPrefix(decoded, "/") {
		return "", false
	}
	if strings.Contains(decoded, "//") || strings.Contains(decoded, "/./") || strings.Contains(decoded, "/../") || strings.HasSuffix(decoded, "/.") || strings.HasSuffix(decoded, "/..") {
		return "", false
	}
	cleaned := path.Clean(decoded)
	if cleaned != decoded && cleaned+"/" != decoded {
		return "", false
	}
	if cleaned == "/" {
		return "", false
	}
	return cleaned, true
}

// IsFreeLimitGoActiveError reports whether a response carries the OpenCode Go free-limit error.
func IsFreeLimitGoActiveError(status int, body []byte) bool {
	if status != http.StatusTooManyRequests || len(body) == 0 {
		return false
	}
	lower := bytes.ToLower(body)
	return bytes.Contains(lower, []byte("freelimitgoactiveerror")) ||
		bytes.Contains(lower, []byte("free_limit_go_active_error")) ||
		bytes.Contains(lower, []byte("free-limit-go-active-error"))
}

// ParseRetryAfter extracts a Retry-After duration from headers.
func ParseRetryAfter(headers http.Header, now time.Time) (time.Duration, bool) {
	if len(headers) == 0 {
		return 0, false
	}
	raw := strings.TrimSpace(headers.Get("Retry-After"))
	if raw == "" {
		return 0, false
	}
	if seconds, errParse := strconv.ParseInt(raw, 10, 64); errParse == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second, true
	}
	if deadline, errParse := http.ParseTime(raw); errParse == nil {
		if now.IsZero() {
			now = time.Now()
		}
		delay := deadline.Sub(now)
		if delay < 0 {
			delay = 0
		}
		return delay, true
	}
	return 0, false
}

package auth

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// MaxClientRetryAfter is the longest retry hint sent to clients. Internal
// cooldown state may last longer; only the hint on the response is capped so
// that clients honouring Retry-After never sleep for hours or days.
const MaxClientRetryAfter = 10 * time.Minute

const maxClientRetryAfterSeconds = int64(MaxClientRetryAfter / time.Second)

// CapRetryAfterSeconds clamps a client-facing Retry-After value in seconds.
func CapRetryAfterSeconds(seconds int64) int64 {
	if seconds > maxClientRetryAfterSeconds {
		return maxClientRetryAfterSeconds
	}
	return seconds
}

// CapRetryAfterValue clamps a single Retry-After or Retry-After-Ms header value.
// Other headers and unparseable values are returned unchanged. An HTTP-date
// Retry-After beyond the cap is rewritten as the capped delay in seconds.
func CapRetryAfterValue(name, value string) string {
	trimmed := strings.TrimSpace(value)
	switch http.CanonicalHeaderKey(name) {
	case "Retry-After":
		if seconds, errParse := strconv.ParseInt(trimmed, 10, 64); errParse == nil {
			if seconds > maxClientRetryAfterSeconds {
				return strconv.FormatInt(maxClientRetryAfterSeconds, 10)
			}
			return value
		}
		if at, errParse := http.ParseTime(trimmed); errParse == nil && time.Until(at) > MaxClientRetryAfter {
			return strconv.FormatInt(maxClientRetryAfterSeconds, 10)
		}
	case "Retry-After-Ms":
		if millis, errParse := strconv.ParseFloat(trimmed, 64); errParse == nil && millis > float64(MaxClientRetryAfter/time.Millisecond) {
			return strconv.FormatInt(int64(MaxClientRetryAfter/time.Millisecond), 10)
		}
	}
	return value
}

// CapRetryAfterHeaders clamps Retry-After and Retry-After-Ms in h in place.
// Value slices are replaced rather than mutated so shared upstream headers
// are left untouched.
func CapRetryAfterHeaders(h http.Header) {
	for key, values := range h {
		canonical := http.CanonicalHeaderKey(key)
		if canonical != "Retry-After" && canonical != "Retry-After-Ms" {
			continue
		}
		capped := make([]string, len(values))
		for i, value := range values {
			capped[i] = CapRetryAfterValue(canonical, value)
		}
		h[key] = capped
	}
}

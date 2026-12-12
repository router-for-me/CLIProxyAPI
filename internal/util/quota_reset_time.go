package util

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ParseQuotaResetTimestamp accepts the absolute reset formats used by upstream
// rate-limit headers: positive Unix seconds, RFC3339 and HTTP-date timestamps.
func ParseQuotaResetTimestamp(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if sec, err := strconv.ParseFloat(raw, 64); err == nil {
		if math.IsNaN(sec) || math.IsInf(sec, 0) || sec <= 0 || sec >= float64(math.MaxInt64) {
			return time.Time{}, false
		}
		whole := int64(sec)
		nanos := int64((sec - float64(whole)) * 1e9)
		return time.Unix(whole, nanos), true
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, true
	}
	if t, err := http.ParseTime(raw); err == nil {
		return t, true
	}
	return time.Time{}, false
}

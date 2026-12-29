package auth

import (
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
)

// MetadataMu coordinates credential classification with Claude metadata updates
// and file auth-kind inheritance (which also updates attributes). Auth values
// are copied, so the lock must not be embedded in them. Do not call locking
// classification or metadata helpers while holding it, even for reads.
var MetadataMu sync.RWMutex

// LastRefreshMetadataKeys lists the canonical metadata keys used to persist
// credential last-refresh timestamps in precedence order.
var LastRefreshMetadataKeys = []string{"last_refresh", "lastRefresh", "last_refreshed_at", "lastRefreshedAt"}

// IsValidRefreshTimestamp reports whether ts is a non-zero JSON-serializable
// refresh timestamp within RFC 3339 years 1..9999 in UTC.
func IsValidRefreshTimestamp(ts time.Time) bool {
	if ts.IsZero() {
		return false
	}
	year := ts.UTC().Year()
	return year >= 1 && year <= 9999
}

// LastRefreshTimestampFromMetadata extracts the first valid non-zero
// last-refresh timestamp in UTC from credential metadata.
func LastRefreshTimestampFromMetadata(meta map[string]any) (time.Time, bool) {
	if len(meta) == 0 {
		return time.Time{}, false
	}
	for _, key := range LastRefreshMetadataKeys {
		raw, ok := meta[key]
		if !ok || raw == nil {
			continue
		}
		ts, okParse := ParseTimeValue(raw)
		if !okParse || !IsValidRefreshTimestamp(ts) {
			continue
		}
		return ts.UTC(), true
	}
	return time.Time{}, false
}

// ParseTimeValue parses common string, time.Time, and numeric Unix timestamp
// values stored in credential metadata.
func ParseTimeValue(v any) (time.Time, bool) {
	switch value := v.(type) {
	case time.Time:
		if !value.IsZero() {
			return value, true
		}
	case string:
		s := strings.TrimSpace(value)
		if s == "" {
			return time.Time{}, false
		}
		layouts := []string{
			time.RFC3339,
			time.RFC3339Nano,
			"2006-01-02 15:04:05",
			"2006-01-02 15:04",
			"2006-01-02T15:04:05Z07:00",
		}
		for _, layout := range layouts {
			if ts, err := time.Parse(layout, s); err == nil {
				return ts, true
			}
		}
		if unix, err := strconv.ParseInt(s, 10, 64); err == nil {
			return NormaliseUnixTimestamp(unix), true
		}
	case float64:
		if math.IsNaN(value) || math.IsInf(value, 0) || value <= float64(math.MinInt64) || value >= float64(math.MaxInt64) {
			return time.Time{}, false
		}
		return NormaliseUnixTimestamp(int64(value)), true
	case int:
		return NormaliseUnixTimestamp(int64(value)), true
	case int32:
		return NormaliseUnixTimestamp(int64(value)), true
	case int64:
		return NormaliseUnixTimestamp(value), true
	case json.Number:
		if i, err := value.Int64(); err == nil {
			return NormaliseUnixTimestamp(i), true
		}
		if f, err := value.Float64(); err == nil {
			if math.IsNaN(f) || math.IsInf(f, 0) || f <= float64(math.MinInt64) || f >= float64(math.MaxInt64) {
				return time.Time{}, false
			}
			return NormaliseUnixTimestamp(int64(f)), true
		}
	}
	return time.Time{}, false
}

// NormaliseUnixTimestamp converts a positive Unix seconds or milliseconds timestamp to time.Time.
func NormaliseUnixTimestamp(raw int64) time.Time {
	if raw <= 0 {
		return time.Time{}
	}
	// Heuristic: treat values with millisecond precision (>1e12) accordingly.
	if raw > 1_000_000_000_000 {
		return time.UnixMilli(raw)
	}
	return time.Unix(raw, 0)
}

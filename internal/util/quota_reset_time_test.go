package util

import (
	"net/http"
	"testing"
	"time"
)

func TestParseQuotaResetTimestamp(t *testing.T) {
	expected := time.Unix(1797000000, 500000000)
	for _, raw := range []string{"1797000000.5", expected.Format(time.RFC3339Nano)} {
		actual, ok := ParseQuotaResetTimestamp(raw)
		if !ok || !actual.Equal(expected) {
			t.Fatalf("parse %q = %v, %v", raw, actual, ok)
		}
	}
	whole := time.Unix(1797000000, 0)
	for _, raw := range []string{"1797000000", whole.UTC().Format(http.TimeFormat)} {
		actual, ok := ParseQuotaResetTimestamp(raw)
		if !ok || !actual.Equal(whole) {
			t.Fatalf("parse %q = %v, %v", raw, actual, ok)
		}
	}
	for _, raw := range []string{"", " ", "NaN", "+Inf", "-Inf", "1e100", "9223372036854775808", "0", "-1", "invalid"} {
		if _, ok := ParseQuotaResetTimestamp(raw); ok {
			t.Fatalf("accepted invalid timestamp %q", raw)
		}
	}
}

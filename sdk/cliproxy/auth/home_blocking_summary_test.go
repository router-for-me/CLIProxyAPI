package auth

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestHomeDispatchMixedBlockingReasons(t *testing.T) {
	const summary = "temporary overload (2), quota cooldown (1)"
	for _, tc := range []struct{ name, payload, want string }{
		{"legacy", `{"error":{"type":"model_cooldown","message":"cooling","retry_after_ms":75,"request_retry":0}}`, ""},
		{"cooldown", `{"error":{"type":"model_cooldown","message":"cooling","retry_after_ms":75,"request_retry":0,"blocking_reasons":{"temporary_overload":2,"quota_cooldown":1}}}`, summary},
		{"unavailable", `{"error":{"type":"auth_unavailable","message":"no auth available (blocked: temporary overload (2), quota cooldown (1))","blocking_reasons":{"temporary_overload":2,"quota_cooldown":1}}}`, summary},
		{"empty retry round", `{"error":{"type":"auth_not_found","message":"no auth available","blocking_reasons":{"unauthorized":1,"other":2}}}`, "unauthorized (1), other (2)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := decodeHomeDispatchError([]byte(tc.payload))
			if err == nil || AuthUnavailableBlockingSummary(err) != tc.want || (tc.want != "" && strings.Count(err.Error(), tc.want) != 1) {
				t.Fatalf("unexpected error: %v", err)
			}
			var base *Error
			if !errors.As(err, &base) {
				t.Fatal("lost typed error")
			}
			if tc.name == "unavailable" || tc.name == "empty retry round" {
				wantCode := "auth_unavailable"
				if tc.name == "empty retry round" {
					wantCode = "auth_not_found"
				}
				if base.Code != wantCode || base.HTTPStatus != 503 {
					t.Fatal("lost unavailable status")
				}
				return
			}
			var cooldown *homeDispatchRetryAfterError
			if !errors.As(err, &cooldown) || cooldown.StatusCode() != 429 || cooldown.RetryAfter() == nil || *cooldown.RetryAfter() != 75*time.Millisecond {
				t.Fatal("lost cooldown deadline")
			}
			if limit, ok := cooldown.RequestRetryLimit(); !ok || limit != 0 {
				t.Fatal("lost explicit retry limit")
			}
		})
	}
}

package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestRoundPickFailureErrorPrefersPoolCooldownOnUsageLimit(t *testing.T) {
	errPick := newModelCooldownError("gpt-5.1-codex", "codex", 8*time.Minute)
	upstream := &Error{
		HTTPStatus: http.StatusTooManyRequests,
		Code:       "usage_limit_reached",
		Message:    "The usage limit has been reached",
	}

	got := roundPickFailureError(nil, upstream, errPick)
	if got != errPick {
		t.Fatalf("roundPickFailureError() = %T (%v), want pool *modelCooldownError %v", got, got, errPick)
	}
}

func TestRoundPickFailureErrorKeepsNonQuotaUpstreamError(t *testing.T) {
	errPick := newModelCooldownError("gpt-5.1-codex", "codex", 8*time.Minute)
	upstream := &Error{
		HTTPStatus: http.StatusTooManyRequests,
		Code:       "rate_limit_error",
		Message:    "too many requests",
	}

	got := roundPickFailureError(nil, upstream, errPick)
	var authErr *Error
	if !errors.As(got, &authErr) || authErr == nil || authErr.Code != "rate_limit_error" {
		t.Fatalf("roundPickFailureError() = %T (%v), want upstream rate_limit_error", got, got)
	}
}

func TestRoundPickFailureErrorKeepsFallbackCancellation(t *testing.T) {
	errPick := newModelCooldownError("gpt-5.1-codex", "codex", 8*time.Minute)
	upstream := &Error{
		HTTPStatus: http.StatusTooManyRequests,
		Code:       "usage_limit_reached",
		Message:    "The usage limit has been reached",
	}

	got := roundPickFailureError(context.Canceled, upstream, errPick)
	if !errors.Is(got, context.Canceled) {
		t.Fatalf("roundPickFailureError() = %T (%v), want context.Canceled", got, got)
	}
}

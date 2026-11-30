package auth

import (
	"net/http"
	"testing"
)

func TestAntigravityTokenRefresh408And429AreNotTerminalRevocations(t *testing.T) {
	t.Parallel()

	antigravityAuth := &Auth{
		ID:       "ag-refresh-transient",
		Provider: "antigravity",
	}

	cases := []struct {
		name string
		err  *Error
	}{
		{
			name: "HTTP 408 Request Timeout",
			err: &Error{
				Code:       "request_timeout",
				Message:    "oauth2 token endpoint timed out",
				HTTPStatus: http.StatusRequestTimeout,
			},
		},
		{
			name: "HTTP 408 with noisy invalid_grant body",
			err: &Error{
				Code:       "timeout",
				Message:    "upstream timeout while checking invalid_grant",
				HTTPStatus: http.StatusRequestTimeout,
			},
		},
		{
			name: "HTTP 429 Too Many Requests",
			err: &Error{
				Code:       "rate_limit",
				Message:    "too many token refresh requests",
				HTTPStatus: http.StatusTooManyRequests,
			},
		},
		{
			name: "HTTP 429 with noisy invalid_grant body",
			err: &Error{
				Code:       "rate_limit",
				Message:    "rate limited: invalid_grant retry later",
				HTTPStatus: http.StatusTooManyRequests,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if isTerminalRefreshError(antigravityAuth, tc.err) {
				t.Fatalf("isTerminalRefreshError(%d) = true, want false", tc.err.HTTPStatus)
			}
			if isInvalidGrantError(tc.err) {
				t.Fatalf("isInvalidGrantError(%d) = true, want false", tc.err.HTTPStatus)
			}
			sanitized := sanitizeRenewalError(antigravityAuth, tc.err)
			if sanitized == nil {
				t.Fatal("sanitizeRenewalError() returned nil")
			}
			if !sanitized.Retryable {
				t.Fatalf("sanitizeRenewalError(%d).Retryable = false, want true (code=%q)", tc.err.HTTPStatus, sanitized.Code)
			}
		})
	}
}

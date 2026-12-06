package executor

import (
	"testing"
	"time"
)

// Issue 8891: Google 429 bodies that carry the reset duration only as
// "Resets in 1h19m6s." (regex gap) or inside a
// type.googleapis.com/google.rpc.LocalizedMessage detail entry (extraction
// gap) must yield the full 4746s retry delay rather than leaving retryAfter
// unset (or falling back to a short front-door Retry-After).
func TestAntigravityIssue8891_ResetsInAndLocalizedMessageRetryAfter(t *testing.T) {
	want := time.Hour + 19*time.Minute + 6*time.Second

	bodies := []struct {
		name string
		body []byte
	}{
		{
			name: "error.message carries Resets in duration",
			body: []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Individual quota reached. Resets in 1h19m6s."}}`),
		},
		{
			name: "google.rpc.LocalizedMessage detail carries Resets in duration",
			body: []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"Individual quota reached. Resets in 1h19m6s."}]}}`),
		},
	}

	for _, tc := range bodies {
		t.Run(tc.name, func(t *testing.T) {
			if decision := decideAntigravity429WithHeaders(tc.body, nil); decision.retryAfter == nil || *decision.retryAfter != want {
				t.Fatalf("decideAntigravity429WithHeaders.retryAfter = %v, want %v", decision.retryAfter, want)
			}
			err429 := newAntigravityStatusErrWithHeaders(429, nil, tc.body)
			if err429.RetryAfter() == nil || *err429.RetryAfter() != want {
				t.Fatalf("newAntigravityStatusErrWithHeaders(429).RetryAfter() = %v, want %v", err429.RetryAfter(), want)
			}
		})
	}
}

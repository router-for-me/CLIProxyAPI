package helps

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"
)

func TestUnwrapGoogleRPCErrorObjectBytes(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			name: "plain_object_unchanged",
			in:   `{"error":{"code":429}}`,
			want: `{"error":{"code":429}}`,
		},
		{
			name: "array_wrapped_object",
			in:   `[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}]`,
			want: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`,
		},
		{
			name: "whitespace_prefixed_array_wrapped_object",
			in:   "  \n\t [ { \"error\": { \"code\": 403 } } ]  ",
			want: `{ "error": { "code": 403 } }`,
		},
		{
			name: "empty_array_unchanged",
			in:   "[]",
			want: "[]",
		},
		{
			name: "non_object_array_unchanged",
			in:   "[1,2,3]",
			want: "[1,2,3]",
		},
		{
			name: "invalid_json_array_unchanged",
			in:   `[{"error":`,
			want: `[{"error":`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := string(UnwrapGoogleRPCErrorObjectBytes([]byte(tc.in)))
			if got != tc.want {
				t.Fatalf("UnwrapGoogleRPCErrorObjectBytes(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestIsAntigravityTPURetryableError(t *testing.T) {
	markers := []string{
		"PREFILL_QUEUE_OVERLOADED",
		"Overloaded prefill queue",
		"PREFILL_QUEUE_PREEMPTED",
		"Overloaded local recovery queue",
		"OVERLOADED_TOO_MANY_RETRIES_PER_REQUEST",
		"OVERLOADED_TOO_MANY_RETRIES_PER_STUB",
		"Thread is cancelled before we get prefill results",
		"Pony address resolution failed",
		"DECODE_PREEMPTED",
		"Preempted out of decode queue",
		"TPU device returned error",
		"TPU_EXECUTE_ERROR",
		"THROTTLED_TASK_LIMIT",
		"incomplete envelope: unexpected EOF",
	}

	for _, marker := range markers {
		if !IsAntigravityTPURetryableError([]byte(`{"error":{"message":"`+marker+`"}}`), nil) {
			t.Fatalf("IsAntigravityTPURetryableError(body %q) = false, want true", marker)
		}
		if !IsAntigravityTPURetryableError(nil, errors.New("upstream: "+marker)) {
			t.Fatalf("IsAntigravityTPURetryableError(err %q) = false, want true", marker)
		}
	}

	if IsAntigravityTPURetryableError([]byte(`{"error":{"message":"generic unavailable"}}`), nil) {
		t.Fatal("IsAntigravityTPURetryableError(generic) = true, want false")
	}
	if IsAntigravityTPURetryableError(nil, context.Canceled) {
		t.Fatal("IsAntigravityTPURetryableError(context.Canceled) = true, want false")
	}
	if IsAntigravityTPURetryableError(nil, context.DeadlineExceeded) {
		t.Fatal("IsAntigravityTPURetryableError(context.DeadlineExceeded) = true, want false")
	}
}

func TestParseAntigravityPolicyError(t *testing.T) {
	tests := []struct {
		reason       string
		wantCredTerm bool
		wantReqTerm  bool
	}{
		{reason: "MONETIZATION_DENIED", wantCredTerm: true, wantReqTerm: false},
		{reason: "GEMINI_ENTERPRISE_LICENSE_NOT_VALID", wantCredTerm: true, wantReqTerm: false},
		{reason: "GEMINI_ENTERPRISE_LICENSE_REQUIRED", wantCredTerm: true, wantReqTerm: false},
		{reason: "INELIGIBLE_ACCOUNT", wantCredTerm: true, wantReqTerm: false},
		{reason: "INELIGIBLE_BYOM_DOWNGRADE", wantCredTerm: true, wantReqTerm: false},
		{reason: "UNSUPPORTED_CLIENT", wantCredTerm: false, wantReqTerm: true},
		{reason: "AI_POLICY_REQUIRED", wantCredTerm: false, wantReqTerm: true},
		{reason: "AI_POLICY_SOFT_BLOCK_BANNER", wantCredTerm: false, wantReqTerm: true},
		{reason: "AI_POLICY_SOFT_BLOCK_CLI", wantCredTerm: false, wantReqTerm: true},
		{reason: "TOS_VIOLATION", wantCredTerm: true, wantReqTerm: true},
	}

	for _, tc := range tests {
		for _, wrapped := range []bool{false, true} {
			raw := `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + tc.reason + `"}]}}`
			if wrapped {
				raw = "[" + raw + "]"
			}
			reason, credTerm, reqTerm := ParseAntigravityPolicyError([]byte(raw))
			if reason != tc.reason || credTerm != tc.wantCredTerm || reqTerm != tc.wantReqTerm {
				t.Fatalf("ParseAntigravityPolicyError(%s wrapped=%v) = (%q,%v,%v), want (%q,%v,%v)", tc.reason, wrapped, reason, credTerm, reqTerm, tc.reason, tc.wantCredTerm, tc.wantReqTerm)
			}
		}
	}

	if reason, credTerm, reqTerm := ParseAntigravityPolicyError([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED"}}`)); reason != "" || credTerm || reqTerm {
		t.Fatalf("ParseAntigravityPolicyError(plain 403) = (%q,%v,%v), want empty/false/false", reason, credTerm, reqTerm)
	}

	rejected := []struct {
		name string
		body string
	}{
		{
			name: "untyped_detail_in_error_details",
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"UNSUPPORTED_CLIENT"}]}}`,
		},
		{
			name: "untyped_tos_detail_array_wrapped",
			body: `[{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"TOS_VIOLATION"}]}}]`,
		},
		{
			name: "non_error_info_detail_type",
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","reason":"UNSUPPORTED_CLIENT"}]}}`,
		},
		{
			name: "top_level_reason_only",
			body: `{"reason":"UNSUPPORTED_CLIENT"}`,
		},
		{
			name: "error_reason_without_error_info",
			body: `{"error":{"code":403,"reason":"AI_POLICY_REQUIRED"}}`,
		},
		{
			name: "top_level_details_without_error_wrapper",
			body: `{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_CLIENT"}]}`,
		},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			reason, credTerm, reqTerm := ParseAntigravityPolicyError([]byte(tc.body))
			if reason != "" || credTerm || reqTerm {
				t.Fatalf("ParseAntigravityPolicyError(%s) = (%q,%v,%v), want empty/false/false", tc.name, reason, credTerm, reqTerm)
			}
		})
	}

	tosPrecedence := []struct {
		name string
		body string
	}{
		{
			name: "unsupported_client_then_tos_violation",
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_CLIENT"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
		},
		{
			name: "tos_violation_then_unsupported_client",
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_CLIENT"}]}}`,
		},
	}
	for _, tc := range tosPrecedence {
		for _, wrapped := range []bool{false, true} {
			raw := tc.body
			if wrapped {
				raw = "[" + raw + "]"
			}
			reason, credTerm, reqTerm := ParseAntigravityPolicyError([]byte(raw))
			if reason != "TOS_VIOLATION" || !credTerm || !reqTerm {
				t.Fatalf("ParseAntigravityPolicyError(%s wrapped=%v) = (%q,%v,%v), want (TOS_VIOLATION,true,true)", tc.name, wrapped, reason, credTerm, reqTerm)
			}
		}
	}
}

func TestMapGoogleRPCStatusToHTTP(t *testing.T) {
	tests := []struct {
		name   string
		code   int
		status string
		want   int
	}{
		{name: "http_400_passthrough", code: 400, want: 400},
		{name: "http_429_passthrough", code: 429, want: 429},
		{name: "http_503_passthrough", code: 503, want: 503},
		{name: "grpc_3_invalid_argument", code: 3, want: http.StatusBadRequest},
		{name: "grpc_4_deadline_exceeded", code: 4, want: http.StatusGatewayTimeout},
		{name: "grpc_5_not_found", code: 5, want: http.StatusNotFound},
		{name: "grpc_7_permission_denied", code: 7, want: http.StatusForbidden},
		{name: "grpc_8_resource_exhausted", code: 8, want: http.StatusTooManyRequests},
		{name: "grpc_12_unimplemented", code: 12, want: http.StatusNotImplemented},
		{name: "grpc_13_internal", code: 13, want: http.StatusInternalServerError},
		{name: "grpc_14_unavailable", code: 14, want: http.StatusServiceUnavailable},
		{name: "grpc_16_unauthenticated", code: 16, want: http.StatusUnauthorized},
		{name: "status_unavailable_fallback", code: 0, status: "UNAVAILABLE", want: http.StatusServiceUnavailable},
		{name: "status_resource_exhausted_fallback", code: 0, status: "RESOURCE_EXHAUSTED", want: http.StatusTooManyRequests},
		{name: "status_permission_denied_fallback", code: 0, status: "PERMISSION_DENIED", want: http.StatusForbidden},
		{name: "status_unauthenticated_fallback", code: 0, status: "UNAUTHENTICATED", want: http.StatusUnauthorized},
		{name: "unknown_defaults_502", code: 0, status: "UNKNOWN_REASON", want: http.StatusBadGateway},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := MapGoogleRPCStatusToHTTP(tc.code, tc.status); got != tc.want {
				t.Fatalf("MapGoogleRPCStatusToHTTP(%d, %q) = %d, want %d", tc.code, tc.status, got, tc.want)
			}
		})
	}
}

func TestAntigravityTPURetryBackoff(t *testing.T) {
	if got := AntigravityTPURetryBackoff(0, nil); got != 100*time.Millisecond {
		t.Fatalf("attempt 0 backoff = %v, want 100ms", got)
	}
	if got := AntigravityTPURetryBackoff(1, nil); got != 200*time.Millisecond {
		t.Fatalf("attempt 1 backoff = %v, want 200ms", got)
	}
	if got := AntigravityTPURetryBackoff(2, nil); got != 400*time.Millisecond {
		t.Fatalf("attempt 2 backoff = %v, want 400ms", got)
	}
	if got := AntigravityTPURetryBackoff(-1, nil); got != 100*time.Millisecond {
		t.Fatalf("negative attempt backoff = %v, want 100ms", got)
	}
	short := 50 * time.Millisecond
	if got := AntigravityTPURetryBackoff(0, &short); got != 50*time.Millisecond {
		t.Fatalf("short retryAfter backoff = %v, want 50ms", got)
	}
	long := 5 * time.Second
	if got := AntigravityTPURetryBackoff(0, &long); got != 100*time.Millisecond {
		t.Fatalf("long retryAfter backoff = %v, want 100ms exponential delay", got)
	}
}

func TestCloneAntigravityAttemptRequest(t *testing.T) {
	baseReq, errNew := http.NewRequest(http.MethodPost, "https://example.invalid/v1internal:generateContent", nil)
	if errNew != nil {
		t.Fatalf("NewRequest error = %v", errNew)
	}
	baseReq.Header.Set("Authorization", "Bearer tok")
	baseReq.Header.Set("X-Test", "abc")

	payload := []byte(`{"hello":"world"}`)
	ctx := context.Background()
	req1, err1 := CloneAntigravityAttemptRequest(ctx, baseReq, payload)
	if err1 != nil {
		t.Fatalf("CloneAntigravityAttemptRequest(1) error = %v", err1)
	}
	req2, err2 := CloneAntigravityAttemptRequest(ctx, baseReq, payload)
	if err2 != nil {
		t.Fatalf("CloneAntigravityAttemptRequest(2) error = %v", err2)
	}
	b1, _ := io.ReadAll(req1.Body)
	b2, _ := io.ReadAll(req2.Body)
	if string(b1) != string(payload) || string(b2) != string(payload) {
		t.Fatalf("cloned bodies = (%q, %q), want %q", string(b1), string(b2), string(payload))
	}
	if req1.Header.Get("Authorization") != "Bearer tok" || req2.Header.Get("X-Test") != "abc" {
		t.Fatalf("cloned headers lost values: req1=%v req2=%v", req1.Header, req2.Header)
	}
	req1.Header.Set("X-Test", "mutated")
	if req2.Header.Get("X-Test") != "abc" {
		t.Fatalf("cloned headers share map: req2 X-Test = %q", req2.Header.Get("X-Test"))
	}
}

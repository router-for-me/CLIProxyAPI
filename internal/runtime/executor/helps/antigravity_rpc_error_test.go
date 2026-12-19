package helps

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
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
		{
			name: "multi_element_array_unwraps_error_at_index_1",
			in:   `[{"candidates":[]},{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}]`,
			want: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`,
		},
		{
			name: "multi_element_array_unwraps_response_error_at_index_2",
			in:   `[{"candidates":[]},{"candidates":[{"index":0}]},{"response":{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}}]`,
			want: `{"response":{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}}`,
		},
		{
			name: "null_error_placeholder_at_index_0_does_not_mask_index_1_error",
			in:   `[{"candidates":[],"error":null},{"error":{"code":403,"status":"PERMISSION_DENIED"}}]`,
			want: `{"error":{"code":403,"status":"PERMISSION_DENIED"}}`,
		},
		{
			name: "non_object_at_index_0_unwraps_error_object_at_index_1",
			in:   `[null,{"error":{"code":429}}]`,
			want: `{"error":{"code":429}}`,
		},
		{
			name: "oauth_string_error_at_index_1",
			in:   `[{"candidates":[]},{"error":"invalid_scope"}]`,
			want: `{"error":"invalid_scope"}`,
		},
		{
			name: "multi_element_array_without_error_falls_back_to_index_0",
			in:   `[{"candidates":[]},{"candidates":[{"index":0}]}]`,
			want: `{"candidates":[]}`,
		},
		{
			name: "truncated_multi_element_array_preserved_unchanged",
			in:   `[{"candidates":[]},{"error":{"code":429,"retryDelay":"300`,
			want: `[{"candidates":[]},{"error":{"code":429,"retryDelay":"300`,
		},
		{
			name: "empty_error_object_at_index_0_does_not_mask_index_1_error",
			in:   `[{"error":{}},{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}]`,
			want: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`,
		},
		{
			name: "code_zero_error_placeholder_at_index_0_does_not_mask_index_1_error",
			in:   `[{"error":{"code":0}},{"error":{"code":429,"message":"You exceeded your daily quota"}}]`,
			want: `{"error":{"code":429,"message":"You exceeded your daily quota"}}`,
		},
		{
			name: "response_code_zero_placeholder_at_index_0_does_not_mask_index_1_response_error",
			in:   `[{"response":{"error":{"code":"0"}}},{"response":{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}}]`,
			want: `{"response":{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}}`,
		},
		{
			name: "truncated_array_missing_closing_bracket_unwraps_complete_error_object",
			in:   `[{"error":{"code":9,"status":"FAILED_PRECONDITION","message":"incomplete envelope: unexpected EOF"}}`,
			want: `{"error":{"code":9,"status":"FAILED_PRECONDITION","message":"incomplete envelope: unexpected EOF"}}`,
		},
		{
			name: "truncated_multi_element_array_missing_closing_bracket_unwraps_complete_index_1_error",
			in:   `[{"candidates":[]},{"error":{"code":9,"status":"FAILED_PRECONDITION","message":"incomplete envelope: unexpected EOF"}}`,
			want: `{"error":{"code":9,"status":"FAILED_PRECONDITION","message":"incomplete envelope: unexpected EOF"}}`,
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

func TestIssue8782MultiElementRPCArrayErrorClassifiers(t *testing.T) {
	now := time.Unix(1700000000, 0)

	hardQuotaArr := []byte(`[{"candidates":[]},{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"You exceeded your daily quota"}}]`)
	if !IsAntigravityHardQuotaExhaustedMessage(hardQuotaArr) {
		t.Fatal("IsAntigravityHardQuotaExhaustedMessage(arr[1] error) = false, want true")
	}

	scopeMsgArr := []byte(`[{"candidates":[]},{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Request had insufficient authentication scopes: ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}]`)
	if !IsAICodeInsufficientScopeError(http.StatusForbidden, scopeMsgArr) {
		t.Fatal("IsAICodeInsufficientScopeError(403, arr[1] unstructured scope error) = false, want true")
	}

	scopeOAuthArr := []byte(`[{"candidates":[]},{"error":"invalid_scope"}]`)
	if !IsAICodeInsufficientScopeError(http.StatusBadRequest, scopeOAuthArr) {
		t.Fatal("IsAICodeInsufficientScopeError(400, arr[1] invalid_scope) = false, want true")
	}

	incompleteEnvArr := []byte(`[{"candidates":[]},{"error":{"code":400,"status":"UNKNOWN","message":"incomplete envelope: unexpected EOF"}}]`)
	if !IsAntigravityIncompleteEnvelopeUnexpectedEOF(http.StatusBadRequest, incompleteEnvArr) {
		t.Fatal("IsAntigravityIncompleteEnvelopeUnexpectedEOF(400, arr[1] error) = false, want true")
	}

	longDelayArr := []byte(`[{"candidates":[]},{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"300s"}]}}]`)
	if !ExceedsAntigravityRetryDelayCeiling(nil, longDelayArr, now) {
		t.Fatal("ExceedsAntigravityRetryDelayCeiling(arr[1] 300s RetryInfo) = false, want true")
	}

	truncatedDelayArr := []byte(`[{"candidates":[]},{"error":{"code":429,"details":[{"retryDelay":"300`)
	if !ExceedsAntigravityRetryDelayCeiling(nil, truncatedDelayArr, now) {
		t.Fatal("ExceedsAntigravityRetryDelayCeiling(truncated arr[1] retryDelay) = false, want true")
	}

	codeZeroThenHardQuota := []byte(`[{"error":{"code":0}},{"error":{"code":429,"message":"You exceeded your daily quota"}}]`)
	if !IsAntigravityHardQuotaExhaustedMessage(codeZeroThenHardQuota) {
		t.Fatal("IsAntigravityHardQuotaExhaustedMessage(code 0 then 429 hard quota) = false, want true")
	}

	emptyErrThenHardQuota := []byte(`[{"error":{}},{"error":{"code":429,"message":"You exceeded your daily quota"}}]`)
	if !IsAntigravityHardQuotaExhaustedMessage(emptyErrThenHardQuota) {
		t.Fatal("IsAntigravityHardQuotaExhaustedMessage(empty error then 429 hard quota) = false, want true")
	}

	missingBracketFailedPrecond := []byte(`[{"error":{"code":9,"status":"FAILED_PRECONDITION","message":"incomplete envelope: unexpected EOF"}}`)
	if IsAntigravityIncompleteEnvelopeUnexpectedEOF(http.StatusBadRequest, missingBracketFailedPrecond) {
		t.Fatal("IsAntigravityIncompleteEnvelopeUnexpectedEOF(400, missing ] FAILED_PRECONDITION) = true, want false")
	}

	missingBracketCandidateThenFailedPrecond := []byte(`[{"candidates":[]},{"error":{"code":9,"status":"FAILED_PRECONDITION","message":"incomplete envelope: unexpected EOF"}}`)
	if IsAntigravityIncompleteEnvelopeUnexpectedEOF(http.StatusBadRequest, missingBracketCandidateThenFailedPrecond) {
		t.Fatal("IsAntigravityIncompleteEnvelopeUnexpectedEOF(400, missing ] candidate then FAILED_PRECONDITION) = true, want false")
	}

	completeShortThenTruncatedDelay := []byte(`[{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"2s"}]}},{"error":{"code":429,"details":[{"retryDelay":"300`)
	if !ExceedsAntigravityRetryDelayCeiling(nil, completeShortThenTruncatedDelay, now) {
		t.Fatal("ExceedsAntigravityRetryDelayCeiling(complete short err then truncated retryDelay) = false, want true")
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
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			reason, credTerm, reqTerm := ParseAntigravityPolicyError([]byte(tc.body))
			if reason != "" || credTerm || reqTerm {
				t.Fatalf("ParseAntigravityPolicyError(%s) = (%q,%v,%v), want empty/false/false", tc.name, reason, credTerm, reqTerm)
			}
		})
	}

	t.Run("top_level_typed_details_are_request_terminal", func(t *testing.T) {
		body := []byte(`{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_CLIENT"}]}`)
		if reason, credTerm, reqTerm := ParseAntigravityPolicyError(body); reason != "UNSUPPORTED_CLIENT" || credTerm || !reqTerm {
			t.Fatalf("typed policy refusal = (%q, %v, %v), want a terminal request refusal", reason, credTerm, reqTerm)
		}
	})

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

func TestAntigravityHub2360ErrorClassifiers(t *testing.T) {
	t.Run("TPU marker 15 matches case-insensitively", func(t *testing.T) {
		for _, sample := range []string{
			"model unreachable due to incomplete envelope: unexpected EOF",
			"model unreachable due to incomplete envelope: unexpected eof",
			"MODEL UNREACHABLE DUE TO INCOMPLETE ENVELOPE: UNEXPECTED EOF",
		} {
			if !IsAntigravityTPURetryableError([]byte(`{"error":{"message":"`+sample+`"}}`), nil) {
				t.Fatalf("IsAntigravityTPURetryableError(body %q) = false, want true", sample)
			}
			if !IsAntigravityTPURetryableError(nil, errors.New("upstream: "+sample)) {
				t.Fatalf("IsAntigravityTPURetryableError(err %q) = false, want true", sample)
			}
		}
	})

	t.Run("IsAntigravityPlainText502Error matches all 6 Hub 2.36.0 substrings", func(t *testing.T) {
		positives := []string{
			"<html><title>502 Bad Gateway</title></html>",
			"upstream failed: 502: Bad Gateway",
			"proxy returned HTTP 502 from backend",
			"gateway error status 502 while dialing",
			"backend error (code 502) retry later",
			"upstream response code: 502",
		}
		for _, sample := range positives {
			if !IsAntigravityPlainText502Error([]byte(sample)) {
				t.Fatalf("IsAntigravityPlainText502Error(%q) = false, want true", sample)
			}
		}
		negatives := []string{
			"",
			"200 OK",
			"503 Service Unavailable",
			"code 503)",
			`{"error":{"code":500,"message":"internal gateway error"}}`,
		}
		for _, sample := range negatives {
			if IsAntigravityPlainText502Error([]byte(sample)) {
				t.Fatalf("IsAntigravityPlainText502Error(%q) = true, want false", sample)
			}
		}
	})

	t.Run("IsAntigravityIncompleteEnvelopeUnexpectedEOF matches only HTTP 0/400 with UNKNOWN/INVALID_ARGUMENT or absent code", func(t *testing.T) {
		positives := []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "http_400_plain_text",
				status: http.StatusBadRequest,
				body:   "incomplete envelope: unexpected EOF",
			},
			{
				name:   "status_0_plain_text_marker_15",
				status: 0,
				body:   "model unreachable due to incomplete envelope: unexpected eof",
			},
			{
				name:   "http_400_grpc_code_2_unknown",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":2,"status":"UNKNOWN","message":"incomplete envelope: unexpected EOF"}}`,
			},
			{
				name:   "http_400_grpc_code_3_invalid_argument_array",
				status: http.StatusBadRequest,
				body:   `[{"error":{"code":3,"status":"INVALID_ARGUMENT","message":"model unreachable due to incomplete envelope: unexpected EOF"}}]`,
			},
			{
				name:   "http_400_http_code_400_invalid_argument",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"incomplete envelope: unexpected EOF"}}`,
			},
			{
				name:   "http_400_json_no_code_or_status",
				status: http.StatusBadRequest,
				body:   `{"error":{"message":"incomplete envelope: unexpected EOF"}}`,
			},
		}
		for _, tc := range positives {
			t.Run(tc.name, func(t *testing.T) {
				if !IsAntigravityIncompleteEnvelopeUnexpectedEOF(tc.status, []byte(tc.body)) {
					t.Fatalf("IsAntigravityIncompleteEnvelopeUnexpectedEOF(%d, %q) = false, want true", tc.status, tc.body)
				}
			})
		}

		negatives := []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "unrelated_400_schema_error",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Invalid JSON payload received: unknown field"}}`,
			},
			{
				name:   "http_400_failed_precondition_status",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":400,"status":"FAILED_PRECONDITION","message":"incomplete envelope: unexpected EOF"}}`,
			},
			{
				name:   "http_400_grpc_code_9_failed_precondition",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":9,"message":"incomplete envelope: unexpected EOF"}}`,
			},
			{
				name:   "http_403_status_rejected",
				status: http.StatusForbidden,
				body:   `{"error":{"code":3,"status":"INVALID_ARGUMENT","message":"incomplete envelope: unexpected EOF"}}`,
			},
			{
				name:   "http_500_status_rejected",
				status: http.StatusInternalServerError,
				body:   "incomplete envelope: unexpected EOF",
			},
			{
				name:   "empty_body",
				status: http.StatusBadRequest,
				body:   "",
			},
		}
		for _, tc := range negatives {
			t.Run(tc.name, func(t *testing.T) {
				if IsAntigravityIncompleteEnvelopeUnexpectedEOF(tc.status, []byte(tc.body)) {
					t.Fatalf("IsAntigravityIncompleteEnvelopeUnexpectedEOF(%d, %q) = true, want false", tc.status, tc.body)
				}
			})
		}
	})

	t.Run("AntigravityRetryDelayCeiling equals 240s", func(t *testing.T) {
		if AntigravityRetryDelayCeiling != 240*time.Second {
			t.Fatalf("AntigravityRetryDelayCeiling = %v, want 240s", AntigravityRetryDelayCeiling)
		}
	})

	t.Run("IsAntigravityHardBillingReason covers all 7 Hub 2.36.0 codes", func(t *testing.T) {
		hardBilling := []string{
			"MONETIZATION_DENIED",
			"USER_SPEND_CAP_EXCEEDED",
			"PREPAID_BALANCE_EXHAUSTED",
			"PROJECT_SPEND_CAP_EXHAUSTED",
			"INSUFFICIENT_G1_CREDITS_BALANCE",
			"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED",
			"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED",
		}
		for _, reason := range hardBilling {
			if !IsAntigravityHardBillingReason(reason) {
				t.Fatalf("IsAntigravityHardBillingReason(%q) = false, want true", reason)
			}
			if !IsAntigravityHardBillingReason("  " + reason + " ") {
				t.Fatalf("IsAntigravityHardBillingReason(trimmed %q) = false, want true", reason)
			}
		}
		for _, nonBilling := range []string{"", "QUOTA_EXHAUSTED", "RATE_LIMIT_EXCEEDED", "MODEL_CAPACITY_EXHAUSTED", "LOCATION_NOT_ELIGIBLE", "PROJECT_DISABLED"} {
			if IsAntigravityHardBillingReason(nonBilling) {
				t.Fatalf("IsAntigravityHardBillingReason(%q) = true, want false", nonBilling)
			}
		}
	})

	t.Run("IsAntigravityHardQuotaExhaustedMessage covers 4 substrings and 12 Gemini markers without domain false positives", func(t *testing.T) {
		markers := []string{
			"You exceeded your quota per day",
			"Daily request limit exceeded",
			"Please check your billing account configuration",
			"Individual quota reached for this tier",
			"Quota exceeded for metric generate_content_tokens_per_model_per_user",
			"Upgrade at https://one.google.com/ai to continue",
			"See https://aistudio.google.com/docs/billing#project-spend-caps",
			"See https://aistudio.google.com/docs/billing#tier-spend-caps",
			"See https://aistudio.google.com/docs/billing#prepay",
			"See https://ai.google.dev/gemini-api/docs/billing#project-spend-caps",
			"See https://ai.google.dev/gemini-api/docs/billing#tier-spend-caps",
			"See https://ai.google.dev/gemini-api/docs/billing#prepay",
			"Manage at https://ai.studio/spend",
			"Manage at https://ai.studio/billing",
			"Manage at https://ai.studio/projects",
		}
		for _, msg := range markers {
			obj := `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"` + msg + `"}}`
			arr := "[" + obj + "]"
			if !IsAntigravityHardQuotaExhaustedMessage([]byte(obj)) {
				t.Fatalf("IsAntigravityHardQuotaExhaustedMessage(obj %q) = false, want true", msg)
			}
			if !IsAntigravityHardQuotaExhaustedMessage([]byte(arr)) {
				t.Fatalf("IsAntigravityHardQuotaExhaustedMessage(arr %q) = false, want true", msg)
			}
			if !IsAntigravityHardQuotaExhaustedMessage([]byte(msg)) {
				t.Fatalf("IsAntigravityHardQuotaExhaustedMessage(plain %q) = false, want true", msg)
			}
		}

		// Structured QuotaFailure and Help details must also match.
		quotaFailureBody := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/generate_content_tokens_per_model_per_user"}]}]}}`)
		if !IsAntigravityHardQuotaExhaustedMessage(quotaFailureBody) {
			t.Fatal("IsAntigravityHardQuotaExhaustedMessage(QuotaFailure) = false, want true")
		}
		helpLinkBody := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.Help","links":[{"url":"https://ai.studio/billing"}]}]}}`)
		if !IsAntigravityHardQuotaExhaustedMessage(helpLinkBody) {
			t.Fatal("IsAntigravityHardQuotaExhaustedMessage(Help link) = false, want true")
		}

		// Domain field containing "daily-cloudcode-pa.googleapis.com" MUST NOT false-positive.
		softWithDailyDomain := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"You have exhausted your capacity on this model. Your quota will reset after 0s.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","domain":"daily-cloudcode-pa.googleapis.com"}]}}`)
		if IsAntigravityHardQuotaExhaustedMessage(softWithDailyDomain) {
			t.Fatal("IsAntigravityHardQuotaExhaustedMessage(daily domain) = true, want false")
		}
		if IsAntigravityHardQuotaExhaustedMessage([]byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Too many requests per minute"}}`)) {
			t.Fatal("IsAntigravityHardQuotaExhaustedMessage(per minute) = true, want false")
		}
	})

	t.Run("ParseAntigravityPolicyError covers new account-wide denials and excludes LOCATION_NOT_ELIGIBLE", func(t *testing.T) {
		credTerminalReasons := []string{
			"ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER",
			"BILLING_DISABLED",
			"CONSUMER_INVALID",
			"SERVICE_DISABLED",
			"API_KEY_INVALID",
			"ACCESS_TOKEN_EXPIRED",
			"PREPAID_BALANCE_EXHAUSTED",
			"USER_SPEND_CAP_EXCEEDED",
			"PROJECT_SPEND_CAP_EXHAUSTED",
			"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED",
			"SECURITY_POLICY_VIOLATED",
			"ACCOUNT_STATE_INVALID",
			"USER_PROJECT_DENIED",
			"PROJECT_DISABLED",
			"INSUFFICIENT_G1_CREDITS_BALANCE",
			"GEMINI_ENTERPRISE_USER_QUOTA_EXCEEDED",
			"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED",
		}
		for _, r := range credTerminalReasons {
			raw := `[{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + r + `"}]}}]`
			gotReason, credTerm, reqTerm := ParseAntigravityPolicyError([]byte(raw))
			if gotReason != r || !credTerm || reqTerm {
				t.Fatalf("ParseAntigravityPolicyError(%s) = (%q,%v,%v), want (%q,true,false)", r, gotReason, credTerm, reqTerm, r)
			}
		}

		raw := []byte(`{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE"}]}}`)
		if reason, credTerm, reqTerm := ParseAntigravityPolicyError(raw); reason != "" || credTerm || reqTerm {
			t.Fatalf("LOCATION_NOT_ELIGIBLE = (%q,%v,%v), want empty/false/false", reason, credTerm, reqTerm)
		}
	})

	t.Run("ExtractAntigravityAIPolicyRequiredID extracts metadata pa_id from object and array payloads", func(t *testing.T) {
		obj := `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":"  pa-policy-2360  "}}]}}`
		if got := ExtractAntigravityAIPolicyRequiredID([]byte(obj)); got != "pa-policy-2360" {
			t.Fatalf("ExtractAntigravityAIPolicyRequiredID(obj) = %q, want pa-policy-2360", got)
		}
		arr := "[" + obj + "]"
		if got := ExtractAntigravityAIPolicyRequiredID([]byte(arr)); got != "pa-policy-2360" {
			t.Fatalf("ExtractAntigravityAIPolicyRequiredID(arr) = %q, want pa-policy-2360", got)
		}
		missingID := `{"error":{"code":403,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED"}]}}`
		if got := ExtractAntigravityAIPolicyRequiredID([]byte(missingID)); got != "" {
			t.Fatalf("ExtractAntigravityAIPolicyRequiredID(missing) = %q, want empty", got)
		}
		otherReason := `{"error":{"code":403,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"pa_id":"ignored"}}]}}`
		if got := ExtractAntigravityAIPolicyRequiredID([]byte(otherReason)); got != "" {
			t.Fatalf("ExtractAntigravityAIPolicyRequiredID(other reason) = %q, want empty", got)
		}
	})
}

func TestAntigravityExplicitDenialBeatsGenericReasonsInEitherOrder(t *testing.T) {
	const (
		project = `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"PROJECT_DISABLED"}`
		billing = `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INSUFFICIENT_G1_CREDITS_BALANCE"}`
		generic = `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNAUTHENTICATED","domain":"aicode.googleapis.com"}`
		scope   = `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","domain":"aicode.googleapis.com"}`
	)
	for _, tc := range []struct {
		detail, reason string
		billing        bool
	}{
		{project, "PROJECT_DISABLED", false},
		{billing, "INSUFFICIENT_G1_CREDITS_BALANCE", true},
	} {
		for _, details := range []string{tc.detail + "," + generic + "," + scope, generic + "," + scope + "," + tc.detail} {
			body := []byte(`[{"error":{"details":[]}},{"response":{"error":{"details":[` + details + `]}}}]`)
			if got := HasAntigravityHardBillingReason(body); got != tc.billing {
				t.Fatalf("hard billing for %s = %v, want %v", tc.reason, got, tc.billing)
			}
			if got, credential, request := ParseAntigravityPolicyError(body); got != tc.reason || !credential || request {
				t.Fatalf("policy = (%q,%v,%v), want (%q,true,false)", got, credential, request, tc.reason)
			}
			if got, strict := HasAntigravityStrictDenialErrorInfo(body); !strict || got != tc.reason || IsAICodeInsufficientScopeError(http.StatusForbidden, body) {
				t.Fatalf("strict denial = (%q,%v), want %q without scope fallback", got, strict, tc.reason)
			}
		}
	}
	body := []byte(`{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}`)
	if got, credential, request := ParseAntigravityPolicyError(body); got != "VALIDATION_REQUIRED" || !credential || !request {
		t.Fatalf("validation policy = (%q,%v,%v), want VALIDATION_REQUIRED/true/true", got, credential, request)
	}
}

func TestAntigravityHub2360ReviewRemediationClassifiers(t *testing.T) {
	t.Run("Finding 1: canonical spend-cap EXCEEDED spellings and EXHAUSTED aliases both classify as hard billing and credential-terminal", func(t *testing.T) {
		for _, reason := range []string{
			"PROJECT_SPEND_CAP_EXCEEDED",
			"PROJECT_SPEND_CAP_EXHAUSTED",
			"BILLING_ACCOUNT_SPEND_LIMIT_EXCEEDED",
			"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED",
		} {
			if !IsAntigravityHardBillingReason(reason) {
				t.Fatalf("IsAntigravityHardBillingReason(%q) = false, want true", reason)
			}
			body := []byte(`[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `"}]}}]`)
			if !HasAntigravityHardBillingReason(body) {
				t.Fatalf("HasAntigravityHardBillingReason(%s) = false, want true", reason)
			}
			gotReason, credTerm, reqTerm := ParseAntigravityPolicyError(body)
			if gotReason != reason || !credTerm || reqTerm {
				t.Fatalf("ParseAntigravityPolicyError(%s) = (%q,%v,%v), want (%q,true,false)", reason, gotReason, credTerm, reqTerm, reason)
			}
		}
	})

	t.Run("Finding 2: ExceedsAntigravityRetryDelayCeiling checks response.error and ALL signals without short-circuiting", func(t *testing.T) {
		now := time.Unix(1700000000, 0)
		respErr300 := []byte(`{"response":{"error":{"code":503,"status":"UNAVAILABLE","message":"DECODE_PREEMPTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"300s"}]}}}`)
		if !ExceedsAntigravityRetryDelayCeiling(nil, respErr300, now) {
			t.Fatal("ExceedsAntigravityRetryDelayCeiling(response.error retryDelay=300s) = false, want true")
		}

		zeroBodyWithLongHeader := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"DECODE_PREEMPTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}`)
		if !ExceedsAntigravityRetryDelayCeiling(http.Header{"Retry-After": []string{"300"}}, zeroBodyWithLongHeader, now) {
			t.Fatal("ExceedsAntigravityRetryDelayCeiling(body 0s + Retry-After 300s) = false, want true")
		}

		shortRetryLongQuota := []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"DECODE_PREEMPTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1s"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quotaResetDelay":"250s"}}]}}`)
		if !ExceedsAntigravityRetryDelayCeiling(nil, shortRetryLongQuota, now) {
			t.Fatal("ExceedsAntigravityRetryDelayCeiling(RetryInfo 1s + quotaResetDelay 250s) = false, want true")
		}

		shortRetryLongMsg := []byte(`{"response":{"error":{"code":503,"message":"DECODE_PREEMPTED retry in 5m","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}}`)
		if !ExceedsAntigravityRetryDelayCeiling(nil, shortRetryLongMsg, now) {
			t.Fatal("ExceedsAntigravityRetryDelayCeiling(response.error RetryInfo 0s + message 5m) = false, want true")
		}

		exact240 := []byte(`{"response":{"error":{"code":503,"message":"DECODE_PREEMPTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"240s"}]}}}`)
		if ExceedsAntigravityRetryDelayCeiling(http.Header{"Retry-After": []string{"240"}}, exact240, now) {
			t.Fatal("ExceedsAntigravityRetryDelayCeiling(exact 240s) = true, want false")
		}
	})

	t.Run("Finding 5: IsAntigravityIncompleteEnvelopeUnexpectedEOF ignores non-message JSON fields and explicit code 0", func(t *testing.T) {
		cases := []struct {
			name   string
			status int
			body   string
			want   bool
		}{
			{
				name:   "detail description only in valid JSON 400 must not match",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":400,"message":"Invalid schema","details":[{"description":"incomplete envelope: unexpected EOF"}]}}`,
				want:   false,
			},
			{
				name:   "explicit numeric gRPC code 0 (OK) must not match",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":0,"message":"incomplete envelope: unexpected EOF"}}`,
				want:   false,
			},
			{
				name:   "explicit string code 0 must not match",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":"0","message":"incomplete envelope: unexpected EOF"}}`,
				want:   false,
			},
			{
				name:   "flat JSON with message only matches",
				status: http.StatusBadRequest,
				body:   `{"message":"incomplete envelope: unexpected EOF"}`,
				want:   true,
			},
			{
				name:   "valid JSON with missing code and matching error.message matches",
				status: http.StatusBadRequest,
				body:   `{"error":{"message":"incomplete envelope: unexpected EOF"}}`,
				want:   true,
			},
			{
				name:   "non-JSON plain text still matches",
				status: http.StatusBadRequest,
				body:   `upstream failed: incomplete envelope: unexpected EOF`,
				want:   true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := IsAntigravityIncompleteEnvelopeUnexpectedEOF(tc.status, []byte(tc.body)); got != tc.want {
					t.Fatalf("IsAntigravityIncompleteEnvelopeUnexpectedEOF(%d, %q) = %v, want %v", tc.status, tc.body, got, tc.want)
				}
			})
		}
	})

	t.Run("Finding 6: daily hostname tokens do not false-positive as hard quota", func(t *testing.T) {
		nonQuota := []string{
			"HTTP 502 from daily-cloudcode-pa.googleapis.com",
			"failed dialing daily-cloudcode-pa:443",
			"connection reset by daily.googleapis.com",
			"https://daily-sandbox-cloudcode-pa.googleapis.com/v1internal:generateContent",
			"dailymotion proxy error",
		}
		for _, msg := range nonQuota {
			if IsAntigravityHardQuotaExhaustedMessage([]byte(msg)) {
				t.Fatalf("IsAntigravityHardQuotaExhaustedMessage(%q) = true, want false", msg)
			}
		}
		quota := []string{
			"Quota exceeded: 100 requests per day",
			"Daily limit reached",
			"You exhausted your quota daily.",
			"Quota exhausted (daily)",
		}
		for _, msg := range quota {
			if !IsAntigravityHardQuotaExhaustedMessage([]byte(msg)) {
				t.Fatalf("IsAntigravityHardQuotaExhaustedMessage(%q) = false, want true", msg)
			}
		}
	})
}

func TestAntigravityHub2360Round2PartialJSONAndDailyMatching(t *testing.T) {
	t.Run("Fix 2: MaxRetryDelayWithHeaders and ExceedsAntigravityRetryDelayCeiling handle partial/truncated JSON", func(t *testing.T) {
		now := time.Unix(1700000000, 0)

		// Truncated JSON with complete >240s retryDelay.
		partial300 := []byte(`{"error":{"code":503,"details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"300s"}`)
		gotMax := MaxRetryDelayWithHeaders(nil, partial300, now)
		if gotMax == nil || *gotMax != 300*time.Second {
			t.Fatalf("MaxRetryDelayWithHeaders(partial 300s) = %v, want 300s", gotMax)
		}
		if !ExceedsAntigravityRetryDelayCeiling(nil, partial300, now) {
			t.Fatal("ExceedsAntigravityRetryDelayCeiling(partial 300s) = false, want true")
		}

		// Truncated JSON with complete >240s quotaResetDelay.
		partialQuota250 := []byte(`{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"quotaResetDelay":"250s"`)
		gotQuotaMax := MaxRetryDelayWithHeaders(nil, partialQuota250, now)
		if gotQuotaMax == nil || *gotQuotaMax != 250*time.Second {
			t.Fatalf("MaxRetryDelayWithHeaders(partial quotaResetDelay 250s) = %v, want 250s", gotQuotaMax)
		}
		if !ExceedsAntigravityRetryDelayCeiling(nil, partialQuota250, now) {
			t.Fatal("ExceedsAntigravityRetryDelayCeiling(partial quotaResetDelay 250s) = false, want true")
		}

		// Truncated JSON with >240s message duration.
		partialMsg5m := []byte(`{"error":{"code":503,"message":"DECODE_PREEMPTED retry in 5m"`)
		gotMsgMax := MaxRetryDelayWithHeaders(nil, partialMsg5m, now)
		if gotMsgMax == nil || *gotMsgMax != 5*time.Minute {
			t.Fatalf("MaxRetryDelayWithHeaders(partial msg 5m) = %v, want 5m", gotMsgMax)
		}
		if !ExceedsAntigravityRetryDelayCeiling(nil, partialMsg5m, now) {
			t.Fatal("ExceedsAntigravityRetryDelayCeiling(partial msg 5m) = false, want true")
		}

		// Truncated retryDelay / quotaResetDelay values before EOF conservatively trip ceiling.
		truncatedCases := [][]byte{
			[]byte(`{"error":{"code":503,"details":[{"retryDelay":"999`),
			[]byte(`{"error":{"code":503,"details":[{"retryDelay":`),
			[]byte(`{"error":{"details":[{"retryDelay`),
			[]byte(`{"error":{"code":429,"details":[{"metadata":{"quotaResetDelay":"1h`),
			[]byte(`{"error":{"code":429,"details":[{"metadata":{"quotaResetDelay"`),
			[]byte(`{"error":{"details":[{"quotaResetDelay`),
		}
		for _, raw := range truncatedCases {
			if !ExceedsAntigravityRetryDelayCeiling(nil, raw, now) {
				t.Fatalf("ExceedsAntigravityRetryDelayCeiling(%q) = false, want true (conservative cap on truncated key)", string(raw))
			}
		}

		// Partial JSON with complete short retryDelay (2s) and truncated trailing unrelated field stays within ceiling.
		partialShort := []byte(`{"error":{"code":503,"details":[{"retryDelay":"2s","other":"trunc`)
		gotShort := MaxRetryDelayWithHeaders(nil, partialShort, now)
		if gotShort == nil || *gotShort != 2*time.Second {
			t.Fatalf("MaxRetryDelayWithHeaders(partial 2s) = %v, want 2s", gotShort)
		}
		if ExceedsAntigravityRetryDelayCeiling(nil, partialShort, now) {
			t.Fatal("ExceedsAntigravityRetryDelayCeiling(partial complete 2s) = true, want false")
		}

		// Escaped retryDelay inside a truncated message string is not treated as a JSON key.
		escapedPartial := []byte(`{"error":{"code":503,"message":"debug \"retryDelay\":\"300s\" trunc`)
		if ExceedsAntigravityRetryDelayCeiling(nil, escapedPartial, now) {
			t.Fatal("ExceedsAntigravityRetryDelayCeiling(escaped quote in message) = true, want false")
		}
	})

	t.Run("Fix 4: IsAntigravityHardQuotaExhaustedMessage matches structured daily identifiers while excluding daily Google hosts and dailymotion", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want bool
		}{
			{
				name: "ErrorInfo metadata.quota_limit DailyRequestsPerUser",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quota_limit":"DailyRequestsPerUser"}}]}}`,
				want: true,
			},
			{
				name: "ErrorInfo metadata.quota_metric daily_requests",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quota_metric":"generativelanguage.googleapis.com/daily_requests"}}]}}`,
				want: true,
			},
			{
				name: "ErrorInfo reason DAILY_QUOTA_EXCEEDED",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"DAILY_QUOTA_EXCEEDED"}]}}`,
				want: true,
			},
			{
				name: "QuotaFailure violations quotaId FreeTier-Daily",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier-Daily"}]}]}}`,
				want: true,
			},
			{
				name: "QuotaFailure violations quota_id DailyQuotaLimit",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quota_id":"DailyQuotaLimit"}]}]}}`,
				want: true,
			},
			{
				name: "QuotaFailure violations quotaMetric daily_tokens",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/daily_tokens"}]}]}}`,
				want: true,
			},
			{
				name: "QuotaFailure violations subject user:daily_limit",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"subject":"user:daily_limit"}]}]}}`,
				want: true,
			},
			{
				name: "free-form message with CamelCase DailyRequestsPerUser",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded for quota limit DailyRequestsPerUser"}}`,
				want: true,
			},
			{
				name: "free-form message with snake_case daily_requests_per_user",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded for daily_requests_per_user"}}`,
				want: true,
			},
			{
				name: "ErrorInfo domain daily-cloudcode-pa.googleapis.com excluded",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","domain":"daily-cloudcode-pa.googleapis.com"}]}}`,
				want: false,
			},
			{
				name: "QuotaFailure subject daily-cloudcode-pa.googleapis.com excluded",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"subject":"daily-cloudcode-pa.googleapis.com"}]}]}}`,
				want: false,
			},
			{
				name: "message mentioning daily-cloudcode-pa.googleapis.com excluded",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"upstream error from daily-cloudcode-pa.googleapis.com"}}`,
				want: false,
			},
			{
				name: "dailymotion proxy error excluded",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"dailymotion proxy error"}}`,
				want: false,
			},
			{
				name: "QuotaFailure subject projects/dailymotion excluded",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"subject":"projects/dailymotion"}]}]}}`,
				want: false,
			},
			{
				name: "QuotaFailure subject projects/DAILYMOTION excluded",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"subject":"projects/DAILYMOTION"}]}]}}`,
				want: false,
			},
			{
				name: "ErrorInfo metadata.quota_limit daily-limit matched",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quota_limit":"daily-limit"}}]}}`,
				want: true,
			},
			{
				name: "ErrorInfo metadata.quota_limit daily_limit matched",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quota_limit":"daily_limit"}}]}}`,
				want: true,
			},
			{
				name: "ErrorInfo metadata.quota_limit standalone daily matched",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quota_limit":"daily"}}]}}`,
				want: true,
			},
			{
				name: "ErrorInfo metadata.quota_limit APIDailyRequestsPerUser matched",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quota_limit":"APIDailyRequestsPerUser"}}]}}`,
				want: true,
			},
			{
				name: "ErrorInfo metadata.quota_limit V1DailyRequestsPerUser matched",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quota_limit":"V1DailyRequestsPerUser"}}]}}`,
				want: true,
			},
			{
				name: "free-form message with V1DailyRequestsPerUser matched",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Quota exceeded for V1DailyRequestsPerUser"}}`,
				want: true,
			},
			{
				name: "ErrorInfo metadata.quota_limit perDailyLimit matched",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quota_limit":"perDailyLimit"}}]}}`,
				want: true,
			},
			{
				name: "QuotaFailure subject projects/daily123 excluded",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"subject":"projects/daily123"}]}]}}`,
				want: false,
			},
			{
				name: "QuotaFailure subject projects/123daily excluded",
				body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"subject":"projects/123daily"}]}]}}`,
				want: false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := IsAntigravityHardQuotaExhaustedMessage([]byte(tc.body)); got != tc.want {
					t.Fatalf("IsAntigravityHardQuotaExhaustedMessage(%s) = %v, want %v", tc.body, got, tc.want)
				}
			})
		}
	})

	t.Run("containsDailyQuotaToken handles acronym CamelCase and rejects dailymotion", func(t *testing.T) {
		tokenCases := []struct {
			input string
			want  bool
		}{
			{input: "APIDailyRequestsPerUser", want: true},
			{input: "V1DailyRequestsPerUser", want: true},
			{input: "DailyRequestsPerUser", want: true},
			{input: "DAILY_QUOTA_EXCEEDED", want: true},
			{input: "perDailyLimit", want: true},
			{input: "projects/dailymotion", want: false},
			{input: "projects/DAILYMOTION", want: false},
			{input: "projects/daily123", want: false},
			{input: "projects/123daily", want: false},
			{input: "projects/123DAILY", want: false},
		}
		for _, tc := range tokenCases {
			if got := containsDailyQuotaToken(tc.input); got != tc.want {
				t.Fatalf("containsDailyQuotaToken(%q) = %v, want %v", tc.input, got, tc.want)
			}
		}
	})
}

func TestParseAntigravityLocationNotEligible(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		wantLoc string
		wantOK  bool
	}{
		{
			name:    "object_403_with_detected_location",
			status:  http.StatusForbidden,
			body:    `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Location not eligible","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","domain":"aicode.googleapis.com","metadata":{"detected_location":"CN"}}]}}`,
			wantLoc: "CN",
			wantOK:  true,
		},
		{
			name:    "array_wrapped_403_with_detected_location",
			status:  http.StatusForbidden,
			body:    `[{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"HK"}}]}}]`,
			wantLoc: "HK",
			wantOK:  true,
		},
		{
			name:    "response_wrapped_403_without_detected_location",
			status:  http.StatusForbidden,
			body:    `{"response":{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE"}]}}}`,
			wantLoc: "",
			wantOK:  true,
		},
		{
			name:    "flat_details_403_with_detected_location",
			status:  http.StatusForbidden,
			body:    `{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"RU"}}]}`,
			wantLoc: "RU",
			wantOK:  true,
		},
		{
			name:    "non_403_status_rejected",
			status:  http.StatusBadRequest,
			body:    `{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`,
			wantLoc: "",
			wantOK:  false,
		},
		{
			name:    "tos_violation_not_location_block",
			status:  http.StatusForbidden,
			body:    `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
			wantLoc: "",
			wantOK:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotLoc, gotOK := ParseAntigravityLocationNotEligible(tc.status, []byte(tc.body))
			if gotOK != tc.wantOK || gotLoc != tc.wantLoc {
				t.Fatalf("ParseAntigravityLocationNotEligible(%d, %s) = (%q, %v), want (%q, %v)", tc.status, tc.body, gotLoc, gotOK, tc.wantLoc, tc.wantOK)
			}
		})
	}
}

func TestIsAntigravityBackendPermissionDenied(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{
			name:   "403_permission_denied_no_details",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller does not have permission"}}`,
			want:   true,
		},
		{
			name:   "403_permission_denied_empty_details",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[]}}`,
			want:   true,
		},
		{
			name:   "array_wrapped_403_permission_denied_non_errorinfo_detail",
			status: http.StatusForbidden,
			body:   `[{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"denied"}]}}]`,
			want:   true,
		},
		{
			name:   "403_permission_denied_with_tos_violation_errorinfo_false",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
			want:   false,
		},
		{
			name:   "403_permission_denied_with_ai_policy_required_errorinfo_false",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":"pa-1"}}]}}`,
			want:   false,
		},
		{
			name:   "403_permission_denied_with_validation_required_errorinfo_false",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
			want:   false,
		},
		{
			name:   "403_permission_denied_with_location_not_eligible_errorinfo_false",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE"}]}}`,
			want:   false,
		},
		{
			name:   "403_with_access_token_scope_insufficient_text_false",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
			want:   false,
		},
		{
			name:   "non_403_status_false",
			status: http.StatusUnauthorized,
			body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied"}}`,
			want:   false,
		},
		{
			name:   "403_wrong_rpc_status_false",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"status":"UNAUTHENTICATED","message":"denied"}}`,
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAntigravityBackendPermissionDenied(tc.status, []byte(tc.body)); got != tc.want {
				t.Fatalf("IsAntigravityBackendPermissionDenied(%d, %s) = %v, want %v", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

type safetySignalTestLogRecord struct {
	message string
	data    log.Fields
}

type safetySignalTestWarnHook struct {
	mu      sync.Mutex
	records []safetySignalTestLogRecord
}

func (h *safetySignalTestWarnHook) Levels() []log.Level {
	return []log.Level{log.WarnLevel}
}

func (h *safetySignalTestWarnHook) Fire(entry *log.Entry) error {
	dataCopy := make(log.Fields, len(entry.Data))
	for k, v := range entry.Data {
		dataCopy[k] = v
	}
	h.mu.Lock()
	h.records = append(h.records, safetySignalTestLogRecord{
		message: entry.Message,
		data:    dataCopy,
	})
	h.mu.Unlock()
	return nil
}

func (h *safetySignalTestWarnHook) snapshot() []safetySignalTestLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]safetySignalTestLogRecord, len(h.records))
	copy(out, h.records)
	return out
}

func newTestLogrusWarnHook(t *testing.T) *safetySignalTestWarnHook {
	t.Helper()
	hook := &safetySignalTestWarnHook{}
	logger := log.StandardLogger()
	orig := logger.ReplaceHooks(log.LevelHooks{log.WarnLevel: []log.Hook{hook}})
	t.Cleanup(func() {
		logger.ReplaceHooks(orig)
	})
	return hook
}

func TestObserveAntigravitySafetySignalsProtoWireShapes(t *testing.T) {
	cases := []struct {
		name        string
		authID      string
		wantAuthID  string
		payload     string
		wantLogSubs []string
		wantSignals []string
		wantNoWarn  bool
		wantCount   int
	}{
		{
			name:        "real_introspection_results_array",
			payload:     `{"metadata":{"safetySignals":{"introspectionVerdicts":{"results":[{"name":"c1","label":"l1","verdict":"VIOLATIVE"}]}}}}`,
			wantLogSubs: []string{"introspectionVerdicts=VIOLATIVE"},
			wantSignals: []string{"introspectionVerdicts"},
			wantCount:   1,
		},
		{
			name:        "real_embedding_results_array_nested",
			payload:     `{"response":{"metadata":{"safetySignals":{"embeddingVerdicts":{"results":[{"name":"e1","corpus":"c1","verdict":"VIOLATIVE"}]}}}}}`,
			wantLogSubs: []string{"embeddingVerdicts=VIOLATIVE"},
			wantSignals: []string{"embeddingVerdicts"},
			wantCount:   1,
		},
		{
			name:        "numeric_enum_violative_2",
			authID:      "  auth-proto-test  ",
			wantAuthID:  "auth-proto-test",
			payload:     `{"metadata":{"safetySignals":{"sybillVerdicts":{"verdict":2}}}}`,
			wantLogSubs: []string{"sybillVerdicts=VIOLATIVE"},
			wantSignals: []string{"sybillVerdicts"},
			wantCount:   1,
		},
		{
			name:       "float_2_5_rejected",
			payload:    `{"metadata":{"safetySignals":{"sybillVerdicts":{"verdict":2.5}}}}`,
			wantNoWarn: true,
		},
		{
			name:       "non_violative_enum_0_1_3_rejected",
			payload:    `{"metadata":{"safetySignals":{"sybillVerdicts":{"verdict":1},"introspectionVerdicts":{"results":[{"verdict":3}]},"embeddingVerdicts":{"results":[{"verdict":0}]}}}}`,
			wantNoWarn: true,
		},
		{
			name:        "snake_case_wire_keys_all_three_categories",
			payload:     `{"response":{"metadata":{"safety_signals":{"sybill_verdicts":{"verdict":2},"introspection_verdicts":{"results":[{"verdict":2}]},"embedding_verdicts":{"results":[{"verdict":"VIOLATIVE"}]}}}}}`,
			wantLogSubs: []string{"sybillVerdicts=VIOLATIVE", "introspectionVerdicts=VIOLATIVE", "embeddingVerdicts=VIOLATIVE"},
			wantSignals: []string{"sybillVerdicts", "introspectionVerdicts", "embeddingVerdicts"},
			wantCount:   3,
		},
		{
			name:        "logs_at_most_once_per_category_across_both_paths",
			payload:     `{"metadata":{"safetySignals":{"embeddingVerdicts":{"results":[{"verdict":2}]}}},"response":{"metadata":{"safety_signals":{"embedding_verdicts":{"results":[{"verdict":"VIOLATIVE"}]}}}}}`,
			wantLogSubs: []string{"embeddingVerdicts=VIOLATIVE"},
			wantSignals: []string{"embeddingVerdicts"},
			wantCount:   1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hook := newTestLogrusWarnHook(t)
			raw := []byte(tc.payload)
			orig := bytes.Clone(raw)

			authID := tc.authID
			if authID == "" {
				authID = "auth-proto-test"
			}
			wantAuthID := tc.wantAuthID
			if wantAuthID == "" {
				wantAuthID = "auth-proto-test"
			}

			ObserveAntigravitySafetySignals(authID, raw)
			if !bytes.Equal(raw, orig) {
				t.Fatal("ObserveAntigravitySafetySignals mutated input payload")
			}

			records := hook.snapshot()
			msgs := make([]string, len(records))
			for i, rec := range records {
				msgs[i] = rec.message
			}
			joined := strings.Join(msgs, "\n")
			if tc.wantNoWarn {
				if len(records) != 0 {
					t.Fatalf("expected zero warnings, got: %v", msgs)
				}
				return
			}
			if tc.wantCount > 0 && len(records) != tc.wantCount {
				t.Fatalf("warning count = %d, want %d; msgs=%v", len(records), tc.wantCount, msgs)
			}
			for _, sub := range tc.wantLogSubs {
				if !strings.Contains(joined, sub) {
					t.Fatalf("expected warning containing %q, got: %q", sub, joined)
				}
			}
			if len(tc.wantSignals) > 0 {
				if len(records) != len(tc.wantSignals) {
					t.Fatalf("record count = %d, want %d for signals %v; msgs=%v", len(records), len(tc.wantSignals), tc.wantSignals, msgs)
				}
				for i, wantSignal := range tc.wantSignals {
					rec := records[i]
					if gotSignal, _ := rec.data["signal"].(string); gotSignal != wantSignal {
						t.Fatalf("record[%d] data[signal] = %#v, want %q", i, rec.data["signal"], wantSignal)
					}
					if gotVerdict, _ := rec.data["verdict"].(string); gotVerdict != "VIOLATIVE" {
						t.Fatalf("record[%d] data[verdict] = %#v, want %q", i, rec.data["verdict"], "VIOLATIVE")
					}
					if gotAuthID, _ := rec.data["auth_id"].(string); gotAuthID != wantAuthID {
						t.Fatalf("record[%d] data[auth_id] = %#v, want %q", i, rec.data["auth_id"], wantAuthID)
					}
				}
			}
		})
	}
}

func TestIsAICodeInsufficientScopeErrorTightHTTP400Gate(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{
			name:   "http_400_invalid_argument_echoing_scope_in_message_is_false",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"prompt text referenced ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
			want:   false,
		},
		{
			name:   "http_400_valid_non_rpc_json_echoing_scope_is_false",
			status: http.StatusBadRequest,
			body:   `{"detail":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}`,
			want:   false,
		},
		{
			name:   "http_400_plaintext_echoing_scope_is_false",
			status: http.StatusBadRequest,
			body:   "400 Bad Request: ACCESS_TOKEN_SCOPE_INSUFFICIENT",
			want:   false,
		},
		{
			name:   "http_400_structured_errorinfo_scope_insufficient_is_true",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			want:   true,
		},
		{
			name:   "http_400_oauth_invalid_scope_is_true",
			status: http.StatusBadRequest,
			body:   `{"error":"invalid_scope","error_description":"scope not granted"}`,
			want:   true,
		},
		{
			name:   "http_403_oauth_invalid_scope_string_is_false",
			status: http.StatusForbidden,
			body:   `{"error":"invalid_scope"}`,
			want:   false,
		},
		{
			name:   "http_403_message_scope_insufficient_is_true",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
			want:   true,
		},
		{
			name:   "http_403_structured_errorinfo_scope_insufficient_is_true",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			want:   true,
		},
		{
			name:   "status_0_oauth_invalid_scope_is_true",
			status: 0,
			body:   `{"error":"invalid_scope"}`,
			want:   true,
		},
		{
			name:   "status_0_message_scope_insufficient_is_true",
			status: 0,
			body:   `{"error":{"message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
			want:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAICodeInsufficientScopeError(tc.status, []byte(tc.body)); got != tc.want {
				t.Fatalf("IsAICodeInsufficientScopeError(%d, %s) = %v, want %v", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

func TestAntigravityMixedErrorInfoDenialsRemainTerminal(t *testing.T) {
	body := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED","domain":"aicode.googleapis.com"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"SECURITY_POLICY_VIOLATED","domain":"other.googleapis.com"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","domain":"aicode.googleapis.com"}]}}`)
	if reason, credential, request := ParseAntigravityPolicyError(body); reason != "AI_POLICY_REQUIRED" || !credential || !request {
		t.Fatalf("policy = (%q,%t,%t), want both terminal flags and the canonical-domain safety reason", reason, credential, request)
	}
	tos := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"BILLING_DISABLED","domain":"aicode.googleapis.com"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","domain":"other.googleapis.com"}]}}`)
	if reason, credential, request := ParseAntigravityPolicyError(tos); reason != "TOS_VIOLATION" || !credential || !request {
		t.Fatalf("policy = (%q,%t,%t), want TOS refusal", reason, credential, request)
	}
	suspended := []byte(`{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED","metadata":{"service_suspended_enforcement_id":"opaque"}}]}}`)
	if reason, ok := HasAntigravityStrictDenialErrorInfo(suspended); !ok || reason != "SERVICE_SUSPENDED" {
		t.Fatalf("suspension metadata was hidden by refreshable reason: %q, %v", reason, ok)
	}
}

func TestAntigravityAICodeErrorInfoDomainPriority(t *testing.T) {
	body := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","domain":"aicode.googleapis.com.example","metadata":{"detected_location":"other"}},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","domain":"aicode.googleapis.com","metadata":{"detected_location":"canonical"}}]}}`)
	if location, ok := ParseAntigravityLocationNotEligible(http.StatusForbidden, body); !ok || location != "canonical" {
		t.Fatalf("location = %q, %v, want canonical domain", location, ok)
	}
	if IsAntigravityBackendPermissionDenied(http.StatusForbidden, body) {
		t.Fatal("structured location refusal was mistaken for a bare 403")
	}
	if IsAntigravityContinuationBudgetExhaustedError(http.StatusBadRequest, []byte(`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"max_output_tokens has already been exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`)) {
		t.Fatal("continuation budget text hid a structured safety refusal")
	}
}

func TestIsAntigravityHardQuotaExhaustedMessageFlatDetailsAndCamelCaseMetadata(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "flat_details_errorinfo_snake_quota_limit",
			body: `{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quota_limit":"DailyRequestsPerUser"}}]}`,
			want: true,
		},
		{
			name: "flat_details_errorinfo_camel_quotaLimit",
			body: `{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quotaLimit":"DailyRequestsPerUser"}}]}`,
			want: true,
		},
		{
			name: "flat_details_errorinfo_camel_quotaMetric",
			body: `{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quotaMetric":"generativelanguage.googleapis.com/generate_content_tokens_per_model_per_user"}}]}`,
			want: true,
		},
		{
			name: "array_wrapped_flat_details_quota_failure",
			body: `[{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier-Daily"}]}]}]`,
			want: true,
		},
		{
			name: "flat_details_help_link",
			body: `{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.Help","links":[{"url":"https://ai.studio/billing"}]}]}`,
			want: true,
		},
		{
			name: "flat_details_localized_message",
			body: `{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.LocalizedMessage","locale":"en-US","message":"You exceeded your quota per day"}]}`,
			want: true,
		},
		{
			name: "error_details_errorinfo_camel_quotaLimit",
			body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quotaLimit":"DailyRequestsPerUser"}}]}}`,
			want: true,
		},
		{
			name: "error_details_errorinfo_camel_quotaMetric",
			body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quotaMetric":"generativelanguage.googleapis.com/generate_content_tokens_per_model_per_user"}}]}}`,
			want: true,
		},
		{
			name: "response_error_details_errorinfo_camel_quotaLimit",
			body: `{"response":{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quotaLimit":"DailyRequestsPerUser"}}]}}}`,
			want: true,
		},
		{
			name: "flat_details_errorinfo_daily_domain_excluded",
			body: `{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","domain":"daily-cloudcode-pa.googleapis.com"}]}`,
			want: false,
		},
		{
			name: "flat_details_errorinfo_per_minute_camel_quotaLimit_excluded",
			body: `{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource exhausted","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED","metadata":{"quotaLimit":"RequestsPerMinutePerUser"}}]}`,
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !ojson.ValidBytes([]byte(tc.body)) {
				t.Fatalf("test fixture must be valid JSON: %s", tc.body)
			}
			if got := IsAntigravityHardQuotaExhaustedMessage([]byte(tc.body)); got != tc.want {
				t.Fatalf("IsAntigravityHardQuotaExhaustedMessage(%s) = %v, want %v", tc.body, got, tc.want)
			}
		})
	}
}

func TestExtractAntigravityAIPolicyRequiredIDNumericAndScalarTypes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "numeric_pa_id_in_error_details",
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":123456}}]}}`,
			want: "123456",
		},
		{
			name: "large_int64_pa_id_in_flat_details",
			body: `{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":9007199254740993}}]}`,
			want: "9007199254740993",
		},
		{
			name: "canonical_domain_numeric_pa_id_beats_non_canonical",
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","domain":"other.googleapis.com","metadata":{"pa_id":"fallback-id"}},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","domain":"aicode.googleapis.com","metadata":{"pa_id":424242}}]}}`,
			want: "424242",
		},
		{
			name: "string_pa_id_trimmed",
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":"  pa-777  "}}]}}`,
			want: "pa-777",
		},
		{
			name: "null_pa_id_ignored",
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":null}}]}}`,
			want: "",
		},
		{
			name: "boolean_pa_id_ignored",
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":true}}]}}`,
			want: "",
		},
		{
			name: "object_pa_id_ignored",
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":{"id":"nested"}}}]}}`,
			want: "",
		},
		{
			name: "array_pa_id_ignored",
			body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":["a"]}}]}}`,
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !ojson.ValidBytes([]byte(tc.body)) {
				t.Fatalf("test fixture must be valid JSON: %s", tc.body)
			}
			if got := ExtractAntigravityAIPolicyRequiredID([]byte(tc.body)); got != tc.want {
				t.Fatalf("ExtractAntigravityAIPolicyRequiredID(%s) = %q, want %q", tc.body, got, tc.want)
			}
		})
	}
}

func TestParseAntigravityPolicyErrorContactSupportTOS(t *testing.T) {
	contactSupportReasons := []string{
		"TOS_VIOLATION_CONTACT_SUPPORT",
		"WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT",
	}

	for _, targetReason := range contactSupportReasons {
		t.Run(targetReason, func(t *testing.T) {
			envelopes := []struct {
				name string
				body string
			}{
				{
					name: "object",
					body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + targetReason + `"}]}}`,
				},
				{
					name: "array_wrapped",
					body: `[{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + targetReason + `"}]}}]`,
				},
				{
					name: "response_wrapped",
					body: `{"response":{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + targetReason + `"}]}}}`,
				},
				{
					name: "top_level_details",
					body: `{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + targetReason + `"}]}`,
				},
				{
					name: "outranks_unsupported_client_and_validation_required",
					body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"UNSUPPORTED_CLIENT"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED","domain":"aicode.googleapis.com"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + targetReason + `"}]}}`,
				},
			}
			for _, env := range envelopes {
				reason, credTerm, reqTerm := ParseAntigravityPolicyError([]byte(env.body))
				if reason != targetReason || !credTerm || !reqTerm {
					t.Fatalf("ParseAntigravityPolicyError(%s) = (%q,%v,%v), want (%q,true,true)", env.name, reason, credTerm, reqTerm, targetReason)
				}
				if gotStrict, okStrict := HasAntigravityStrictDenialErrorInfo([]byte(env.body)); !okStrict || gotStrict != targetReason {
					t.Fatalf("HasAntigravityStrictDenialErrorInfo(%s) = (%q,%v), want (%q,true)", env.name, gotStrict, okStrict, targetReason)
				}
			}

			// Untyped details must not produce typed policy classification.
			untypedBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"reason":"` + targetReason + `"}]}}`)
			if reason, credTerm, reqTerm := ParseAntigravityPolicyError(untypedBody); reason != "" || credTerm || reqTerm {
				t.Fatalf("ParseAntigravityPolicyError(untyped) = (%q,%v,%v), want empty/false/false", reason, credTerm, reqTerm)
			}

			// Must override ACCESS_TOKEN_SCOPE_INSUFFICIENT and LOCATION_NOT_ELIGIBLE.
			scopePaired := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","domain":"aicode.googleapis.com"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","domain":"aicode.googleapis.com","metadata":{"detected_location":"CN"}},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + targetReason + `"}]}}`)
			if gotStrict, okStrict := HasAntigravityStrictDenialErrorInfo(scopePaired); !okStrict || gotStrict != targetReason {
				t.Fatalf("HasAntigravityStrictDenialErrorInfo(scopePaired) = (%q,%v), want (%q,true)", gotStrict, okStrict, targetReason)
			}
			if IsAICodeInsufficientScopeError(http.StatusForbidden, scopePaired) {
				t.Fatalf("IsAICodeInsufficientScopeError(403, %s paired) = true, want false", targetReason)
			}
		})
	}
}

func TestExtractAntigravityValidationRequiredKeepsEveryMetadataValueAndRedactsSecrets(t *testing.T) {
	pltSecret := strings.Repeat("A", 900)
	link := "https://accounts.google.com/signin/continue?sarp=1&scc=1&plt=" + pltSecret
	longMsg := "Verify your account to continue: " + strings.Repeat("m", 700)
	body := []byte(`{"error":{"code":403,"message":"Verify your account to continue.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED","domain":"cloudcode-pa.googleapis.com","metadata":{"validation_error_message":"` + longMsg + `","validation_learn_more_link_text":"Learn more","validation_url":"` + link + `"}}]}}`)

	got := ExtractAntigravityValidationRequired(body)

	want := map[string]string{
		"validation_error_message":        longMsg,
		"validation_learn_more_link_text": "Learn more",
		"validation_url":                  "https://accounts.google.com/signin/continue?sarp=1&scc=1&plt=[REDACTED]",
	}
	if len(got) != len(want) {
		t.Fatalf("ExtractAntigravityValidationRequired() = %v, want %v", got, want)
	}
	for key, value := range want {
		if got[key] != value {
			t.Fatalf("ExtractAntigravityValidationRequired()[%q] = %q, want %q", key, got[key], value)
		}
	}
	if strings.Contains(got["validation_url"], pltSecret) {
		t.Fatal("raw plt token leaked in validation_url")
	}
}

func TestExtractAntigravityValidationRequiredBoundsEachValue(t *testing.T) {
	long := strings.Repeat("x", antigravityValidationValueRuneLimit+50)
	body := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED","metadata":{"validation_url":"` + long + `"}}]}}`)

	got := ExtractAntigravityValidationRequired(body)["validation_url"]

	if want := strings.Repeat("x", antigravityValidationValueRuneLimit) + "..."; got != want {
		t.Fatalf("bounded validation_url has %d runes, want %d", len([]rune(got)), len([]rune(want)))
	}
}

func TestExtractAntigravityValidationRequiredIgnoresOtherReasons(t *testing.T) {
	for name, body := range map[string]string{
		"another reason": `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":"pa-1"}}]}}`,
		"untyped detail": `{"error":{"code":403,"reason":"VALIDATION_REQUIRED"}}`,
		"no metadata":    `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"VALIDATION_REQUIRED"}]}}`,
	} {
		if got := ExtractAntigravityValidationRequired([]byte(body)); got != nil {
			t.Fatalf("%s: ExtractAntigravityValidationRequired() = %v, want nil", name, got)
		}
	}
}

package auth

import (
	"net/http"
	"testing"
)

func TestIsAntigravityTransientNotFoundError(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{
			name:   "standard_http_404_with_period",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`,
			want:   true,
		},
		{
			name:   "http_404_without_trailing_period",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"Requested entity was not found","status":"NOT_FOUND"}}`,
			want:   true,
		},
		{
			name:   "http_404_case_insensitive_and_whitespace",
			status: http.StatusNotFound,
			body:   `{"error":{"code":5,"message":"  REQUESTED ENTITY WAS NOT FOUND.  ","status":"not_found"}}`,
			want:   true,
		},
		{
			name:   "in_band_grpc_5_status_zero",
			status: 0,
			body:   `{"error":{"code":5,"message":"Requested entity was not found."}}`,
			want:   true,
		},
		{
			name:   "in_band_not_found_status_string_status_zero",
			status: 0,
			body:   `{"error":{"status":"NOT_FOUND","message":"Requested entity was not found."}}`,
			want:   true,
		},
		{
			name:   "in_band_string_code_not_found_status_zero",
			status: 0,
			body:   `{"error":{"code":"NOT_FOUND","message":"Requested entity was not found."}}`,
			want:   true,
		},
		{
			name:   "array_wrapped_404",
			status: http.StatusNotFound,
			body:   `[{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}]`,
			want:   true,
		},
		{
			name:   "multi_element_array_with_candidate_then_grpc_5",
			status: 0,
			body:   `[{"candidates":[]},{"error":{"code":5,"message":"Requested entity was not found","status":"NOT_FOUND"}}]`,
			want:   true,
		},
		{
			name:   "response_wrapped_404",
			status: http.StatusNotFound,
			body:   `{"response":{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}}`,
			want:   true,
		},
		{
			name:   "http_404_with_diagnostic_debug_info_only",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","detail":"esf miss"}]}}`,
			want:   true,
		},
		{
			name:   "http_404_with_google_rest_not_found_sub_error",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND","errors":[{"message":"Requested entity was not found.","domain":"global","reason":"notFound"}]}}`,
			want:   true,
		},
		{
			name:   "http_404_message_only",
			status: http.StatusNotFound,
			body:   `{"error":{"message":"Requested entity was not found."}}`,
			want:   true,
		},
		{
			name:   "status_zero_without_not_found_code_or_status_rejected",
			status: 0,
			body:   `{"error":{"message":"Requested entity was not found."}}`,
			want:   false,
		},
		{
			name:   "non_404_http_status_rejected",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`,
			want:   false,
		},
		{
			name:   "structured_error_type_model_not_found_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"type":"model_not_found","message":"Requested entity was not found.","status":"NOT_FOUND"}}`,
			want:   false,
		},
		{
			name:   "top_level_type_model_not_found_rejected",
			status: http.StatusNotFound,
			body:   `{"type":"https://example.com/problems/model-not-found","error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`,
			want:   false,
		},
		{
			name:   "response_wrapper_type_model_not_found_rejected",
			status: http.StatusNotFound,
			body:   `{"response":{"type":"model_not_found","error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}}`,
			want:   false,
		},
		{
			name:   "array_second_error_conflicting_code_rejected",
			status: http.StatusNotFound,
			body:   `[{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}},{"error":{"code":403,"message":"Requested entity was not found."}}]`,
			want:   false,
		},
		{
			name:   "array_second_error_explicit_model_message_rejected",
			status: http.StatusNotFound,
			body:   `[{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}},{"error":{"code":404,"message":"model gemini-4-neon-xhigh not found","status":"NOT_FOUND"}}]`,
			want:   false,
		},
		{
			name:   "array_second_error_numeric_conflicting_status_rejected",
			status: http.StatusNotFound,
			body:   `[{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}},{"error":{"code":404,"status":7}}]`,
			want:   false,
		},
		{
			name:   "single_error_numeric_status_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"Requested entity was not found.","status":7}}`,
			want:   false,
		},
		{
			name:   "sub_error_model_not_found_reason_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND","errors":[{"message":"model x not found","domain":"global","reason":"model_not_found"}]}}`,
			want:   false,
		},
		{
			name:   "typed_error_info_denial_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_NOT_FOUND","domain":"aicode.googleapis.com"}]}}`,
			want:   false,
		},
		{
			name:   "untyped_detail_reason_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND","details":[{"reason":"MODEL_NOT_FOUND"}]}}`,
			want:   false,
		},
		{
			name:   "typed_error_info_policy_denial_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_DISABLED"}]}}`,
			want:   false,
		},
		{
			name:   "typed_error_info_in_sibling_array_element_rejected",
			status: http.StatusNotFound,
			body:   `[{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}},{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_NOT_FOUND"}]}]`,
			want:   false,
		},
		{
			name:   "untyped_strict_denial_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND","details":[{"reason":"TOS_VIOLATION"}]}}`,
			want:   false,
		},
		{
			name:   "explicit_model_not_found_message_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"model gemini-4-neon-xhigh not found","status":"NOT_FOUND"}}`,
			want:   false,
		},
		{
			name:   "model_does_not_exist_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"The model gemini-4-neon-xhigh does not exist","status":"NOT_FOUND"}}`,
			want:   false,
		},
		{
			name:   "string_code_model_not_found_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":"model_not_found","message":"Requested entity was not found."}}`,
			want:   false,
		},
		{
			name:   "explicit_code_zero_ok_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":0,"message":"Requested entity was not found."}}`,
			want:   false,
		},
		{
			name:   "conflicting_rpc_code_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":403,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`,
			want:   false,
		},
		{
			name:   "conflicting_rpc_status_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"Requested entity was not found.","status":"PERMISSION_DENIED"}}`,
			want:   false,
		},
		{
			name:   "extra_message_suffix_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"Requested entity was not found. (model foo)","status":"NOT_FOUND"}}`,
			want:   false,
		},
		{
			name:   "double_period_rejected",
			status: http.StatusNotFound,
			body:   `{"error":{"code":404,"message":"Requested entity was not found..","status":"NOT_FOUND"}}`,
			want:   false,
		},
		{
			name:   "string_error_envelope_rejected",
			status: http.StatusNotFound,
			body:   `{"error":"Requested entity was not found."}`,
			want:   false,
		},
		{
			name:   "plain_text_rejected",
			status: http.StatusNotFound,
			body:   "Requested entity was not found.",
			want:   false,
		},
		{
			name:   "empty_body_rejected",
			status: http.StatusNotFound,
			body:   "",
			want:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAntigravityTransientNotFoundError(tc.status, []byte(tc.body)); got != tc.want {
				t.Fatalf("IsAntigravityTransientNotFoundError(%d, %s) = %v, want %v", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

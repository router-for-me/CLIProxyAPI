package helps

import (
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCrossRepoAlignmentHelpsContract(t *testing.T) {
	t.Run("strict 19.3 requires wire HTTP 403 and exact PERMISSION_DENIED with zero ErrorInfo", func(t *testing.T) {
		exact403 := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"backend denied"}}`)
		array403 := []byte(`[{"error":{"code":403,"status":"PERMISSION_DENIED","message":"backend denied"}}]`)
		if !IsAntigravityBackendPermissionDenied(http.StatusForbidden, exact403) {
			t.Fatal("wire HTTP 403 exact PERMISSION_DENIED should match")
		}
		if !IsAntigravityBackendPermissionDenied(http.StatusForbidden, array403) {
			t.Fatal("wire HTTP 403 array-wrapped exact PERMISSION_DENIED should match")
		}
		// Never match HTTP 200 (wire or in-band statusCode == 0).
		if IsAntigravityBackendPermissionDenied(0, exact403) || IsAntigravityBackendPermissionDenied(http.StatusOK, exact403) {
			t.Fatal("HTTP 200 in-band PERMISSION_DENIED must never match")
		}
		// Never match trimmed or case-folded status strings.
		for _, body := range []string{
			`{"error":{"code":403,"status":"permission_denied"}}`,
			`{"error":{"code":403,"status":" PERMISSION_DENIED "}}`,
			`{"error":{"code":403,"status":"PERMISSION_DENIED\n"}}`,
		} {
			if IsAntigravityBackendPermissionDenied(http.StatusForbidden, []byte(body)) {
				t.Fatalf("non-exact status %s must not match", body)
			}
		}
	})

	t.Run("strict denial reasons beat ACCESS_TOKEN_SCOPE_INSUFFICIENT and LOCATION_NOT_ELIGIBLE", func(t *testing.T) {
		strictReasons := []string{
			"ACCOUNT_SUSPENDED",
			"USER_DISABLED",
			"TOS_VIOLATION",
			"AI_POLICY_REQUIRED",
			"VALIDATION_REQUIRED",
			"PREPAID_BALANCE_EXCEEDED",
			"PREPAID_BALANCE_EXHAUSTED",
			"USER_SPEND_CAP_EXCEEDED",
			"USER_SPEND_CAP_EXHAUSTED",
			"PROJECT_SPEND_CAP_EXCEEDED",
			"PROJECT_SPEND_CAP_EXHAUSTED",
			"BILLING_ACCOUNT_SPEND_CAP_EXCEEDED",
			"BILLING_ACCOUNT_SPEND_CAP_EXHAUSTED",
			"INSUFFICIENT_CREDITS",
			"CREDITS_EXHAUSTED",
			"FREE_TIER_LIMIT_EXCEEDED",
			"GEMINI_ENTERPRISE_USER_QUOTA_EXCEEDED",
			"PROJECT_DISABLED",
			"ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER",
			"BILLING_DISABLED",
			"CONSUMER_INVALID",
			"SERVICE_DISABLED",
			"API_KEY_INVALID",
			"INVALID_API_KEY",
			"AUTH_FAILED",
			"UNAUTHENTICATED",
		}
		for _, reason := range strictReasons {
			body := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `"}]}}`)
			gotReason, okStrict := HasAntigravityStrictDenialErrorInfo(body)
			if !okStrict || gotReason != reason {
				t.Fatalf("HasAntigravityStrictDenialErrorInfo(%s) = (%q, %v), want (%q, true)", reason, gotReason, okStrict, reason)
			}
			if IsAICodeInsufficientScopeError(http.StatusForbidden, body) {
				t.Fatalf("%s must beat ACCESS_TOKEN_SCOPE_INSUFFICIENT", reason)
			}
			if _, okLoc := ParseAntigravityLocationNotEligible(http.StatusForbidden, body); okLoc {
				t.Fatalf("%s must beat LOCATION_NOT_ELIGIBLE", reason)
			}
			if IsAntigravityBackendPermissionDenied(http.StatusForbidden, body) {
				t.Fatalf("%s must beat backend 403 fallback", reason)
			}
		}

		for _, billingReason := range []string{
			"PREPAID_BALANCE_EXCEEDED",
			"PREPAID_BALANCE_EXHAUSTED",
			"USER_SPEND_CAP_EXCEEDED",
			"USER_SPEND_CAP_EXHAUSTED",
			"PROJECT_SPEND_CAP_EXCEEDED",
			"PROJECT_SPEND_CAP_EXHAUSTED",
			"BILLING_ACCOUNT_SPEND_CAP_EXCEEDED",
			"BILLING_ACCOUNT_SPEND_CAP_EXHAUSTED",
			"INSUFFICIENT_CREDITS",
			"CREDITS_EXHAUSTED",
			"FREE_TIER_LIMIT_EXCEEDED",
		} {
			if !IsAntigravityHardBillingReason(billingReason) {
				t.Fatalf("IsAntigravityHardBillingReason(%q) = false, want true", billingReason)
			}
		}
	})

	t.Run("IsAICodeInsufficientScopeError ignores non-ErrorInfo INVALID_SCOPE details", func(t *testing.T) {
		nonErrInfo := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","reason":"INVALID_SCOPE"}]}}`)
		if IsAICodeInsufficientScopeError(http.StatusForbidden, nonErrInfo) {
			t.Fatal("non-ErrorInfo DebugInfo with reason=INVALID_SCOPE must be ignored")
		}
		errInfo := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INVALID_SCOPE"}]}}`)
		if !IsAICodeInsufficientScopeError(http.StatusForbidden, errInfo) {
			t.Fatal("ErrorInfo with reason=INVALID_SCOPE must match IsAICodeInsufficientScopeError")
		}
	})

	t.Run("DebugInfo.detail mentioning ACCESS_TOKEN_SCOPE_INSUFFICIENT does not match scope error and allows 19.3 fallback", func(t *testing.T) {
		payloads := []struct {
			name string
			body string
		}{
			{
				name: "object_wrapped_debug_info_detail",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","detail":"trace: ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			},
			{
				name: "array_wrapped_debug_info_detail",
				body: `[{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","detail":"trace: ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}]`,
			},
			{
				name: "response_wrapped_debug_info_detail",
				body: `{"response":{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","detail":"trace: ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}}`,
			},
			{
				name: "non_errorinfo_debug_info_reason",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			},
			{
				name: "typeless_detail_scope_reason",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			},
			{
				name: "array_wrapped_typeless_detail_scope_reason",
				body: `[{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}]`,
			},
			{
				name: "response_wrapped_typeless_detail_scope_reason",
				body: `{"response":{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}}`,
			},
		}
		for _, tc := range payloads {
			t.Run(tc.name, func(t *testing.T) {
				if IsAICodeInsufficientScopeError(http.StatusForbidden, []byte(tc.body)) {
					t.Fatalf("%s must NOT match IsAICodeInsufficientScopeError", tc.name)
				}
				if !IsAntigravityBackendPermissionDenied(http.StatusForbidden, []byte(tc.body)) {
					t.Fatalf("%s must cleanly match IsAntigravityBackendPermissionDenied for 19.3 fallback", tc.name)
				}
			})
		}
		// Contrast: plain-text and OAuth invalid_scope responses still match IsAICodeInsufficientScopeError.
		if !IsAICodeInsufficientScopeError(http.StatusForbidden, []byte("403 ACCESS_TOKEN_SCOPE_INSUFFICIENT")) {
			t.Fatal("plain-text ACCESS_TOKEN_SCOPE_INSUFFICIENT should still match")
		}
		if !IsAICodeInsufficientScopeError(http.StatusBadRequest, []byte(`{"error":"invalid_scope"}`)) {
			t.Fatal("OAuth invalid_scope should still match")
		}
	})

	t.Run("AntigravityAuthMode resolves both auth_mode and authMode across attributes and metadata", func(t *testing.T) {
		cases := []struct {
			name     string
			auth     *cliproxyauth.Auth
			url      string
			wantMode string
			wantOmit bool
		}{
			{
				name:     "attr_auth_mode_business_licensed",
				auth:     &cliproxyauth.Auth{Attributes: map[string]string{"auth_mode": "business_licensed_enterprise"}},
				url:      "https://aicode.googleapis.com/v1alpha:generateContent",
				wantMode: "business_licensed_enterprise",
				wantOmit: true,
			},
			{
				name:     "attr_authMode_business_licensed",
				auth:     &cliproxyauth.Auth{Attributes: map[string]string{"authMode": "business_licensed_enterprise"}},
				url:      "https://aicode.googleapis.com/v1alpha:generateContent",
				wantMode: "business_licensed_enterprise",
				wantOmit: true,
			},
			{
				name:     "meta_authMode_business_licensed",
				auth:     &cliproxyauth.Auth{Metadata: map[string]any{"authMode": "business_licensed_enterprise"}},
				url:      "https://aicode.googleapis.com/v1alpha:generateContent",
				wantMode: "business_licensed_enterprise",
				wantOmit: true,
			},
			{
				name:     "meta_authMode_personal_consumer_cloudcode",
				auth:     &cliproxyauth.Auth{Metadata: map[string]any{"authMode": "personal_consumer"}},
				url:      "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent",
				wantMode: "personal_consumer",
				wantOmit: true,
			},
			{
				name:     "meta_authMode_personal_consumer_aicode_keeps",
				auth:     &cliproxyauth.Auth{Metadata: map[string]any{"authMode": "personal_consumer"}},
				url:      "https://aicode.googleapis.com/v1alpha:generateContent",
				wantMode: "personal_consumer",
				wantOmit: false,
			},
			{
				name:     "attr_authMode_paygo_aicode_omits",
				auth:     &cliproxyauth.Auth{Attributes: map[string]string{"authMode": "business_agent_platform_paygo"}},
				url:      "https://aicode.googleapis.com/v1alpha:generateContent",
				wantMode: "business_agent_platform_paygo",
				wantOmit: true,
			},
			{
				name:     "meta_authMode_paygo_business_aicode_omits",
				auth:     &cliproxyauth.Auth{Metadata: map[string]any{"authMode": "business_agent_platform_paygo"}},
				url:      "https://businessaicode.googleapis.com/v1alpha:generateContent",
				wantMode: "business_agent_platform_paygo",
				wantOmit: true,
			},
			{
				name:     "attr_authMode_business_licensed_business_aicode_keeps",
				auth:     &cliproxyauth.Auth{Attributes: map[string]string{"authMode": "business_licensed_enterprise"}},
				url:      "https://businessaicode.googleapis.com/v1alpha:generateContent",
				wantMode: "business_licensed_enterprise",
				wantOmit: false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				gotMode := AntigravityAuthMode(tc.auth)
				if gotMode != tc.wantMode {
					t.Fatalf("AntigravityAuthMode() = %q, want %q", gotMode, tc.wantMode)
				}
				if gotOmit := antigravity.ShouldOmitAntigravityUserProjectHeader(gotMode, tc.url); gotOmit != tc.wantOmit {
					t.Fatalf("ShouldOmitAntigravityUserProjectHeader(%q, %q) = %v, want %v", gotMode, tc.url, gotOmit, tc.wantOmit)
				}
			})
		}
	})
}

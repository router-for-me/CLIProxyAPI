package antigravity

import "testing"

func TestCrossRepoAlignmentParseGoogleInBandRPCErrorAndStrictDenials(t *testing.T) {
	t.Run("RawStatus preserves exact JSON string without trimming or case folding", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			body          string
			wantRawStatus string
			wantStatus    string
		}{
			{
				name:          "exact_PERMISSION_DENIED",
				body:          `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied"}}`,
				wantRawStatus: "PERMISSION_DENIED",
				wantStatus:    "PERMISSION_DENIED",
			},
			{
				name:          "lowercase_permission_denied",
				body:          `{"error":{"code":403,"status":"permission_denied","message":"denied"}}`,
				wantRawStatus: "permission_denied",
				wantStatus:    "permission_denied",
			},
			{
				name:          "padded_PERMISSION_DENIED",
				body:          `{"error":{"code":403,"status":" PERMISSION_DENIED ","message":"denied"}}`,
				wantRawStatus: " PERMISSION_DENIED ",
				wantStatus:    "PERMISSION_DENIED",
			},
			{
				name:          "numeric_status_leaves_RawStatus_empty",
				body:          `{"error":{"code":403,"status":7,"message":"denied"}}`,
				wantRawStatus: "",
				wantStatus:    "7",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := ParseGoogleInBandRPCError([]byte(tc.body))
				if !ok {
					t.Fatalf("ParseGoogleInBandRPCError(%s) ok = false, want true", tc.body)
				}
				if got.RawStatus != tc.wantRawStatus || got.Status != tc.wantStatus {
					t.Fatalf("RawStatus=%q Status=%q, want RawStatus=%q Status=%q", got.RawStatus, got.Status, tc.wantRawStatus, tc.wantStatus)
				}
			})
		}
	})

	t.Run("unified strict denial reasons match all 43 Home strict account, policy, auth, and hard-billing reasons", func(t *testing.T) {
		strictReasons := []string{
			"ACCOUNT_SUSPENDED",
			"USER_DISABLED",
			"TOS_VIOLATION",
			"AI_POLICY_REQUIRED",
			"AI_POLICY_SOFT_BLOCK_BANNER",
			"AI_POLICY_SOFT_BLOCK_CLI",
			"VALIDATION_REQUIRED",
			"UNSUPPORTED_CLIENT",
			"MONETIZATION_DENIED",
			"GEMINI_ENTERPRISE_LICENSE_NOT_VALID",
			"GEMINI_ENTERPRISE_LICENSE_REQUIRED",
			"INELIGIBLE_ACCOUNT",
			"INELIGIBLE_BYOM_DOWNGRADE",
			"ACCOUNT_NOT_ELIGIBLE_FOR_FREE_TIER",
			"BILLING_DISABLED",
			"CONSUMER_INVALID",
			"SERVICE_DISABLED",
			"API_KEY_INVALID",
			"INVALID_API_KEY",
			"ACCESS_TOKEN_EXPIRED",
			"AUTH_FAILED",
			"UNAUTHENTICATED",
			"PREPAID_BALANCE_EXCEEDED",
			"PREPAID_BALANCE_EXHAUSTED",
			"INSUFFICIENT_CREDITS",
			"CREDITS_EXHAUSTED",
			"INSUFFICIENT_G1_CREDITS_BALANCE",
			"FREE_TIER_LIMIT_EXCEEDED",
			"FREE_TIER_LIMIT_EXHAUSTED",
			"GEMINI_ENTERPRISE_USER_QUOTA_EXCEEDED",
			"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED",
			"PROJECT_DISABLED",
			"USER_SPEND_CAP_EXCEEDED",
			"USER_SPEND_CAP_EXHAUSTED",
			"PROJECT_SPEND_CAP_EXCEEDED",
			"PROJECT_SPEND_CAP_EXHAUSTED",
			"BILLING_ACCOUNT_SPEND_CAP_EXCEEDED",
			"BILLING_ACCOUNT_SPEND_CAP_EXHAUSTED",
			"BILLING_ACCOUNT_SPEND_LIMIT_EXCEEDED",
			"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED",
			"SECURITY_POLICY_VIOLATED",
			"ACCOUNT_STATE_INVALID",
			"USER_PROJECT_DENIED",
		}
		if len(strictReasons) != 43 {
			t.Fatalf("len(strictReasons) = %d, want 43", len(strictReasons))
		}
		seen := make(map[string]struct{}, len(strictReasons))
		for _, reason := range strictReasons {
			if _, dup := seen[reason]; dup {
				t.Fatalf("duplicate strict reason %q in test table", reason)
			}
			seen[reason] = struct{}{}
			if !IsStrictAICodeDenialReason(reason) {
				t.Fatalf("IsStrictAICodeDenialReason(%q) = false, want true", reason)
			}
		}
		for _, variant := range []string{" auth_failed ", "unauthenticated", "invalid_api_key"} {
			if !IsStrictAICodeDenialReason(variant) {
				t.Fatalf("IsStrictAICodeDenialReason(%q) = false, want true", variant)
			}
		}
		for _, nonStrict := range []string{"ACCESS_TOKEN_SCOPE_INSUFFICIENT", "LOCATION_NOT_ELIGIBLE", "INVALID_SCOPE", ""} {
			if IsStrictAICodeDenialReason(nonStrict) {
				t.Fatalf("IsStrictAICodeDenialReason(%q) = true, want false", nonStrict)
			}
		}
	})

	t.Run("only google.rpc.ErrorInfo details set IsScopeInsufficient for INVALID_SCOPE", func(t *testing.T) {
		nonErrorInfoBody := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","reason":"INVALID_SCOPE"},{"@type":"type.googleapis.com/google.rpc.BadRequest","reason":"INVALID_SCOPE"}]}}`
		got, ok := ParseGoogleInBandRPCError([]byte(nonErrorInfoBody))
		if !ok {
			t.Fatal("ParseGoogleInBandRPCError() ok = false, want true")
		}
		if got.IsScopeInsufficient {
			t.Fatal("non-ErrorInfo details carrying INVALID_SCOPE must NOT set IsScopeInsufficient")
		}
		if got.HasErrorInfo {
			t.Fatal("HasErrorInfo = true, want false when no google.rpc.ErrorInfo detail exists")
		}

		errorInfoBody := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INVALID_SCOPE"}]}}`
		gotErrInfo, okErrInfo := ParseGoogleInBandRPCError([]byte(errorInfoBody))
		if !okErrInfo || !gotErrInfo.IsScopeInsufficient || !gotErrInfo.HasErrorInfo {
			t.Fatalf("ErrorInfo INVALID_SCOPE = (ok=%v, scope=%v, hasErrInfo=%v), want (true, true, true)", okErrInfo, gotErrInfo.IsScopeInsufficient, gotErrInfo.HasErrorInfo)
		}
	})

	t.Run("DebugInfo.detail mentioning ACCESS_TOKEN_SCOPE_INSUFFICIENT does not set IsScopeInsufficient", func(t *testing.T) {
		debugInfoBody := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","detail":"backend trace: ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`
		got, ok := ParseGoogleInBandRPCError([]byte(debugInfoBody))
		if !ok {
			t.Fatal("ParseGoogleInBandRPCError() ok = false, want true")
		}
		if got.IsScopeInsufficient {
			t.Fatal("DebugInfo.detail carrying ACCESS_TOKEN_SCOPE_INSUFFICIENT must NOT set IsScopeInsufficient")
		}
		if got.HasErrorInfo {
			t.Fatal("HasErrorInfo = true, want false when only DebugInfo detail exists")
		}
		if got.RawStatus != "PERMISSION_DENIED" {
			t.Fatalf("RawStatus = %q, want PERMISSION_DENIED", got.RawStatus)
		}
	})

	t.Run("typeless details permit strict refusals only", func(t *testing.T) {
		for _, tc := range []struct {
			name, body, wantDenial string
		}{
			{
				name: "typeless_access_token_scope_insufficient",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
			},
			{
				name: "typeless_invalid_scope",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"reason":"INVALID_SCOPE"}]}}`,
			},
			{
				name:       "typeless_tos_violation",
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","details":[{"reason":"TOS_VIOLATION"}]}}`,
				wantDenial: "TOS_VIOLATION",
			},
			{
				name: "free_form_reason_is_not_a_denial",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"TOS_VIOLATION"},"request":{"details":[{"reason":"TOS_VIOLATION"}]}}`,
			},
			{
				name: "typeless_location_not_eligible",
				body: `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := ParseGoogleInBandRPCError([]byte(tc.body))
				if !ok {
					t.Fatalf("ParseGoogleInBandRPCError(%s) ok = false, want true", tc.name)
				}
				if got.HasErrorInfo {
					t.Fatalf("%s: HasErrorInfo = true, want false", tc.name)
				}
				if got.IsScopeInsufficient {
					t.Fatalf("%s: IsScopeInsufficient = true, want false", tc.name)
				}
				if got.HasStrictDenial != (tc.wantDenial != "") || got.StrictDenialReason != tc.wantDenial {
					t.Fatalf("%s: HasStrictDenial=%v StrictDenialReason=%q, want %q", tc.name, got.HasStrictDenial, got.StrictDenialReason, tc.wantDenial)
				}
				if got.IsLocationNotEligible || got.DetectedLocation != "" {
					t.Fatalf("%s: IsLocationNotEligible=%v DetectedLocation=%q, want (false, empty)", tc.name, got.IsLocationNotEligible, got.DetectedLocation)
				}
				if len(got.ErrorInfoReasons) != 0 {
					t.Fatalf("%s: ErrorInfoReasons = %v, want empty", tc.name, got.ErrorInfoReasons)
				}
				if got.RawStatus != "PERMISSION_DENIED" {
					t.Fatalf("%s: RawStatus = %q, want PERMISSION_DENIED", tc.name, got.RawStatus)
				}
			})
		}
	})
}

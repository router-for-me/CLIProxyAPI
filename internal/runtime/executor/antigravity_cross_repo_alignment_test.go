package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCrossRepoAlignmentExecutorContracts(t *testing.T) {
	makePaidAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:       id,
			Provider: "antigravity",
			Attributes: map[string]string{
				"aicode_user_tier": "g1-pro-tier",
			},
			Metadata: map[string]any{
				"access_token":  "v1-tok-" + id,
				"refresh_token": "rt-" + id,
				"project_id":    "proj-" + id,
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}

	t.Run("Item2_StrictDenialsBeatScopeInsufficientWithoutCooldownOrFallback", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		reasons := []string{
			"ACCOUNT_SUSPENDED",
			"USER_DISABLED",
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
		}

		for _, reason := range reasons {
			for _, order := range []string{"scope_first", "strict_first"} {
				t.Run(reason+"/"+order, func(t *testing.T) {
					resetAntigravityAICodeCaches()
					var details string
					if order == "scope_first" {
						details = `[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `"}]`
					} else {
						details = `[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"` + reason + `"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]`
					}
					body := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied","details":` + details + `}}`

					var v1internalCalls atomic.Int32
					rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						if req.URL.String() == "https://oauth2.googleapis.com/token" {
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
							}, nil
						}
						if strings.Contains(req.URL.Host, "aicode.googleapis.com") {
							return &http.Response{
								StatusCode: http.StatusForbidden,
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body:       io.NopCloser(strings.NewReader(body)),
							}, nil
						}
						v1internalCalls.Add(1)
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"unexpected-fallback"}]},"finishReason":"STOP"}]}}`)),
						}, nil
					})

					exec := NewAntigravityExecutor(&config.Config{
						Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
					})
					auth := makePaidAuth("strict-" + reason + "-" + order)
					ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

					_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
						Model:   "gemini-2.5-flash",
						Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
					}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
					if errExec == nil {
						t.Fatalf("%s/%s expected error, got nil", reason, order)
					}
					if v1internalCalls.Load() != 0 {
						t.Fatalf("%s/%s unexpectedly fell back to v1internal (%d calls)", reason, order, v1internalCalls.Load())
					}
					if exec.isInAICodeScopeCooldown(auth, antigravityNow()) {
						t.Fatalf("%s/%s must NOT set 1h scope cooldown", reason, order)
					}
				})
			}
		}
	})

	t.Run("Item3_NonErrorInfoInvalidScopeDoesNotSetScopeCooldown", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		exec := NewAntigravityExecutor(&config.Config{})
		auth := makePaidAuth("non-errorinfo-invalid-scope")
		body := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","reason":"INVALID_SCOPE"}]}}`)

		rememberAntigravityAICodeWireDenial(auth, true, http.StatusForbidden, body, false)
		if err := cachedAntigravityAICodeBareDenial(auth); err == nil {
			t.Fatal("expected a cached 403 refusal, not scope cooldown or legacy routing")
		}
		if exec.isInAICodeScopeCooldown(auth, antigravityNow()) {
			t.Fatal("non-ErrorInfo DebugInfo INVALID_SCOPE must NOT trigger 1h scope cooldown")
		}

		authDebug := makePaidAuth("non-errorinfo-debuginfo-scope-detail")
		debugDetailBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","detail":"backend trace: ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)
		rememberAntigravityAICodeWireDenial(authDebug, true, http.StatusForbidden, debugDetailBody, false)
		if err := cachedAntigravityAICodeBareDenial(authDebug); err == nil {
			t.Fatal("expected a cached 403 refusal, not scope cooldown or legacy routing")
		}
		if exec.isInAICodeScopeCooldown(authDebug, antigravityNow()) {
			t.Fatal("DebugInfo.detail containing ACCESS_TOKEN_SCOPE_INSUFFICIENT must NOT trigger 1h scope cooldown")
		}

		authTypeless := makePaidAuth("typeless-detail-scope-reason")
		typelessDetailBody := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)
		rememberAntigravityAICodeWireDenial(authTypeless, true, http.StatusForbidden, typelessDetailBody, false)
		if err := cachedAntigravityAICodeBareDenial(authTypeless); err == nil {
			t.Fatal("expected a cached 403 refusal, not scope cooldown or legacy routing")
		}
		if exec.isInAICodeScopeCooldown(authTypeless, antigravityNow()) {
			t.Fatal("typeless detail carrying ACCESS_TOKEN_SCOPE_INSUFFICIENT must NOT trigger 1h scope cooldown")
		}
	})

	t.Run("Item4_TokenEndpointHTTP200InBandRPCErrorIsTransientWithoutScopeCooldown", func(t *testing.T) {
		cases := []struct {
			name         string
			wireStatus   int
			body         string
			wantHTTPCode int
			wantScopeErr bool
			wantCooldown bool
		}{
			{
				name:         "http_200_rpc_unavailable_is_transient_503",
				wireStatus:   http.StatusOK,
				body:         `{"error":{"code":14,"status":"UNAVAILABLE","message":"token backend temporarily unavailable"}}`,
				wantHTTPCode: http.StatusServiceUnavailable,
				wantScopeErr: false,
				wantCooldown: false,
			},
			{
				name:         "http_200_rpc_resource_exhausted_is_transient_429",
				wireStatus:   http.StatusOK,
				body:         `{"error":{"code":8,"status":"RESOURCE_EXHAUSTED","message":"quota"}}`,
				wantHTTPCode: http.StatusTooManyRequests,
				wantScopeErr: false,
				wantCooldown: false,
			},
			{
				name:         "http_200_empty_error_object_without_access_token_is_transient_502",
				wireStatus:   http.StatusOK,
				body:         `{"error":{}}`,
				wantHTTPCode: http.StatusBadGateway,
				wantScopeErr: false,
				wantCooldown: false,
			},
			{
				name:         "http_200_empty_error_string_without_access_token_is_transient_502",
				wireStatus:   http.StatusOK,
				body:         `{"error":""}`,
				wantHTTPCode: http.StatusBadGateway,
				wantScopeErr: false,
				wantCooldown: false,
			},
			{
				name:         "http_200_whitespace_error_string_without_access_token_is_transient_502",
				wireStatus:   http.StatusOK,
				body:         `{"error":"   "}`,
				wantHTTPCode: http.StatusBadGateway,
				wantScopeErr: false,
				wantCooldown: false,
			},
			{
				name:         "http_200_null_error_without_access_token_returns_401",
				wireStatus:   http.StatusOK,
				body:         `{"error":null}`,
				wantHTTPCode: http.StatusUnauthorized,
				wantScopeErr: false,
				wantCooldown: false,
			},
			{
				name:         "http_200_rpc_500_with_scope_message_is_transient_without_cooldown",
				wireStatus:   http.StatusOK,
				body:         `{"error":{"code":500,"message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				wantHTTPCode: http.StatusInternalServerError,
				wantScopeErr: false,
				wantCooldown: false,
			},
			{
				name:         "http_200_rpc_13_internal_with_scope_errorinfo_is_transient_without_cooldown",
				wireStatus:   http.StatusOK,
				body:         `{"error":{"code":13,"status":"INTERNAL","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantHTTPCode: http.StatusInternalServerError,
				wantScopeErr: false,
				wantCooldown: false,
			},
			{
				name:         "http_500_wire_with_scope_message_is_transient_without_cooldown",
				wireStatus:   http.StatusInternalServerError,
				body:         `{"error":{"code":500,"message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				wantHTTPCode: http.StatusInternalServerError,
				wantScopeErr: false,
				wantCooldown: false,
			},
			{
				name:         "http_200_rpc_400_scope_message_does_not_prove_a_scope_error",
				wireStatus:   http.StatusOK,
				body:         `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				wantHTTPCode: http.StatusBadRequest,
				wantScopeErr: false,
				wantCooldown: false,
			},
			{
				name:         "http_200_rpc_scope_insufficient_sets_scope_cooldown",
				wireStatus:   http.StatusOK,
				body:         `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantScopeErr: true,
				wantCooldown: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				t.Cleanup(resetAntigravityAICodeCaches)

				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: tc.wireStatus,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				})
				exec := NewAntigravityExecutor(&config.Config{})
				auth := makePaidAuth("token-200-" + tc.name)
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

				_, errEx := exec.exchangeAICodeAccessToken(ctx, auth, "rt-"+tc.name)
				if errEx == nil {
					t.Fatalf("exchangeAICodeAccessToken(%s) error = nil, want error", tc.name)
				}
				if errors.Is(errEx, errAICodeScopeMissing) != tc.wantScopeErr {
					t.Fatalf("errors.Is(errAICodeScopeMissing) = %v, want %v (err=%v)", errors.Is(errEx, errAICodeScopeMissing), tc.wantScopeErr, errEx)
				}
				if !tc.wantScopeErr {
					if gotCode := antigravityStatusCodeFromError(errEx); gotCode != tc.wantHTTPCode {
						t.Fatalf("status code = %d, want %d (err=%v)", gotCode, tc.wantHTTPCode, errEx)
					}
				}
				if gotCooldown := exec.isInAICodeScopeCooldown(auth, antigravityNow()); gotCooldown != tc.wantCooldown {
					t.Fatalf("isInAICodeScopeCooldown = %v, want %v", gotCooldown, tc.wantCooldown)
				}
				cacheKey := helps.AntigravityAICodeCacheKey(auth, "")
				if gotShared := helps.IsAntigravityAICodeScopeCooldown(cacheKey, antigravityNow()); gotShared != tc.wantCooldown {
					t.Fatalf("shared IsAntigravityAICodeScopeCooldown = %v, want %v", gotShared, tc.wantCooldown)
				}
			})
		}
	})

	t.Run("Item5_CamelCaseAuthModeOmitsXGoogUserProjectOnConsumerAndBusinessHosts", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			aicodeMode  string
			attrs       map[string]string
			meta        map[string]any
			wantHeader  string
			wantOmitted bool
		}{
			{
				// An administrator endpoint pins the consumer host, where enterprise omits the header.
				name:       "attr_authMode_business_licensed_omits_on_aicode",
				aicodeMode: config.AntigravityAICodeEndpointModeV1Alpha,
				attrs: map[string]string{
					"aicode_user_tier": "g1-pro-tier",
					"authMode":         "business_licensed_enterprise",
					"base_url":         "https://aicode.googleapis.com",
				},
				wantOmitted: true,
			},
			{
				name:       "meta_authMode_business_licensed_omits_on_aicode",
				aicodeMode: config.AntigravityAICodeEndpointModeV1Alpha,
				attrs: map[string]string{
					"aicode_user_tier": "g1-pro-tier",
					"base_url":         "https://aicode.googleapis.com",
				},
				meta: map[string]any{
					"authMode": "business_licensed_enterprise",
				},
				wantOmitted: true,
			},
			{
				// Without an endpoint, enterprise uses Business AICode even in v1internal mode.
				name:       "attr_authMode_business_licensed_keeps_on_default_business_route",
				aicodeMode: config.AntigravityAICodeEndpointModeV1Internal,
				attrs: map[string]string{
					"authMode": "business_licensed_enterprise",
				},
				wantHeader:  "proj-authmode-attr_authMode_business_licensed_keeps_on_default_business_route",
				wantOmitted: false,
			},
			{
				name:       "meta_authMode_business_licensed_keeps_on_default_business_route",
				aicodeMode: config.AntigravityAICodeEndpointModeV1Internal,
				meta: map[string]any{
					"authMode": "business_licensed_enterprise",
				},
				wantHeader:  "proj-authmode-meta_authMode_business_licensed_keeps_on_default_business_route",
				wantOmitted: false,
			},
			{
				name:       "meta_authMode_personal_consumer_omits_on_v1internal",
				aicodeMode: config.AntigravityAICodeEndpointModeV1Internal,
				meta: map[string]any{
					"authMode": "personal_consumer",
				},
				wantOmitted: true,
			},
			{
				name:       "attr_authMode_personal_consumer_keeps_on_aicode",
				aicodeMode: config.AntigravityAICodeEndpointModeV1Alpha,
				attrs: map[string]string{
					"aicode_user_tier": "g1-pro-tier",
					"authMode":         "personal_consumer",
				},
				wantHeader:  "proj-authmode-attr_authMode_personal_consumer_keeps_on_aicode",
				wantOmitted: false,
			},
			{
				name:       "attr_authMode_business_paygo_omits_on_aicode",
				aicodeMode: config.AntigravityAICodeEndpointModeV1Alpha,
				attrs: map[string]string{
					"aicode_user_tier": "g1-pro-tier",
					"authMode":         "business_agent_platform_paygo",
				},
				wantOmitted: true,
			},
			{
				name:       "meta_authMode_business_paygo_omits_on_aicode",
				aicodeMode: config.AntigravityAICodeEndpointModeV1Alpha,
				attrs: map[string]string{
					"aicode_user_tier": "g1-pro-tier",
				},
				meta: map[string]any{
					"authMode": "business_agent_platform_paygo",
				},
				wantOmitted: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				t.Cleanup(resetAntigravityAICodeCaches)
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				var observedProjectHeader string
				var sawHeader bool
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == "https://oauth2.googleapis.com/token" {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-authmode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					}
					_, sawHeader = req.Header["X-Goog-User-Project"]
					observedProjectHeader = req.Header.Get("X-Goog-User-Project")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`)),
					}, nil
				})

				auth := makePaidAuth("authmode-" + tc.name)
				if tc.attrs != nil {
					auth.Attributes = tc.attrs
				} else {
					auth.Attributes = map[string]string{}
				}
				for k, v := range tc.meta {
					auth.Metadata[k] = v
				}
				exec := NewAntigravityExecutor(&config.Config{
					Antigravity: config.AntigravityConfig{AICodeEndpointMode: tc.aicodeMode},
				})
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

				_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
					Model:   "gemini-2.5-flash",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini})
				if errExec != nil {
					t.Fatalf("Execute(%s) error = %v", tc.name, errExec)
				}
				if tc.wantOmitted && sawHeader {
					t.Fatalf("%s expected X-Goog-User-Project omitted, got %q", tc.name, observedProjectHeader)
				}
				if !tc.wantOmitted && (!sawHeader || observedProjectHeader != tc.wantHeader) {
					t.Fatalf("%s X-Goog-User-Project = (%v, %q), want (true, %q)", tc.name, sawHeader, observedProjectHeader, tc.wantHeader)
				}
			})
		}
	})
}

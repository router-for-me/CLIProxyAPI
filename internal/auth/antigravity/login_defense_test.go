package antigravity

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
)

func TestTerminalOAuthGrantErrorRequiresExplicitDenial(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   TerminalOAuthGrantError
	}{
		{"revoked", 400, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`, "invalid_grant"},
		{"reauthentication", 400, `{"error":"invalid_grant","error_subtype":"invalid_rapt"}`, "invalid_rapt"},
		{"client denial", 400, `{"error":"unauthorized_client"}`, "unauthorized_client"},
		{"generic grant", 400, `{"error":"invalid_grant","error_description":"Bad Request"}`, ""},
		{"ordinary request error", 400, `{"error":"invalid_request","error_description":"Check the OAuth client configuration."}`, ""},
		{"service unavailable", 503, `{"error":"invalid_client"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseTerminalOAuthGrantError(tc.status, []byte(tc.body)); got != tc.want {
				t.Fatalf("terminal classification = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLoginOAuthHTTPResponsesDoNotRedirectOrReadUnboundedBodies(t *testing.T) {
	for _, kind := range []string{"token", "userinfo"} {
		for _, status := range []int{http.StatusTemporaryRedirect, http.StatusOK} {
			t.Run(fmt.Sprintf("%s/%d", kind, status), func(t *testing.T) {
				calls := 0
				client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					if calls != 1 {
						t.Fatal("provider response redirect was followed")
					}
					body := `{}`
					if status == http.StatusOK {
						body = `{"padding":"` + strings.Repeat("x", maxAntigravityAuthResponseBytes) + `"}`
					}
					resp := jsonResponse(body)
					resp.StatusCode = status
					resp.Header = make(http.Header)
					resp.Header.Set("Location", "https://oauth.example.test/continue")
					return resp, nil
				})}
				o := NewAntigravityAuth(nil, client)
				var err error
				if kind == "token" {
					_, err = o.ExchangeCodeForTokensWithPKCE(t.Context(), "mock-code", "http://localhost:51121/oauth-callback", "mock-verifier")
				} else {
					_, err = o.FetchUserInfo(t.Context(), "mock-access-token")
				}
				if err == nil || calls != 1 {
					t.Fatalf("calls=%d error=%v, want one failed request", calls, err)
				}
				if status == http.StatusTemporaryRedirect {
					var statusErr *HTTPStatusError
					if !errors.As(err, &statusErr) || statusErr.StatusCode() != status {
						t.Fatalf("unexpected redirect error: %v", err)
					}
				}
			})
		}
	}
}

func TestLoginProjectRequiresPositiveEligibility(t *testing.T) {
	for _, tc := range []struct{ name, response string }{
		{"placeholder", `{"cloudaicompanionProject":"default-cli-project"}`},
		{"location denial", `{"cloudaicompanionProject":"project-example","currentTier":{"id":"free-tier"},"ineligibleTiers":[{"tierId":"free-tier","reasonCode":"UNSUPPORTED_LOCATION"}]}`},
		{"project validation denial", `{"cloudaicompanionProject":"project-example","projectValidationError":{"code":7}}`},
		{"no positively offered onboarding tier", `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			o := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if !strings.HasSuffix(req.URL.Path, ":loadCodeAssist") {
					t.Fatal("unexpected onboarding after absent or denied eligibility")
				}
				return jsonResponse(tc.response), nil
			})})
			if project, err := o.FetchLoginProject(t.Context(), "mock-access-token"); err == nil || project.ID != "" || calls != 1 {
				t.Fatalf("project=%+v, err=%v, calls=%d; want closed failure", project, err, calls)
			}
		})
	}
}

func TestLoginIneligibleTiersFailClosed(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		allowed bool
	}{
		{`{}`, true},
		{`{"ineligibleTiers":[]}`, true},
		{`{"ineligible_tiers":[]}`, true},
		{`{"ineligibleTiers":[{"tierId":"other-tier","tierName":"Other","reasonCode":"VALIDATION_REQUIRED"}]}`, true},
		{`{"ineligibleTiers":null}`, false},
		{`{"ineligibleTiers":{}}`, false},
		{`{"ineligibleTiers":["other-tier"]}`, false},
		{`{"ineligibleTiers":[{}]}`, false},
		{`{"ineligibleTiers":[{"tierId":"other-tier","tier_id":"free-tier"}]}`, false},
		{`{"ineligibleTiers":[{"tierId":"other-tier","reasonCode":22}]}`, false},
		{`{"ineligibleTiers":[{"tierId":"other-tier","reasonCode":"NEW_REASON"}]}`, false},
		{`{"ineligibleTiers":[{"tierId":"other-tier"}]}`, false},
		{`{"ineligible_tiers":[{"tier_id":"free-tier"}]}`, false},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			var data map[string]any
			if errDecode := json.Unmarshal([]byte(tc.raw), &data); errDecode != nil {
				t.Fatal(errDecode)
			}
			if err := validateLoginEligibility(data, "free-tier"); (err == nil) != tc.allowed {
				t.Fatalf("allowed=%v error=%v", tc.allowed, err)
			}
		})
	}
}

func TestLoginUserInfoV2VerifiedIdentity(t *testing.T) {
	o := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.String() != UserInfoEndpoint || req.Header.Get("Authorization") != "Bearer oauth-fixture" {
			t.Fatal("identity request did not use the fixed v2 userInfo endpoint and the login bearer")
		}
		return jsonResponse(`{"id":"10001","email":"user@example.test","verified_email":true,"name":"Example User","hd":"example.test"}`), nil
	})})
	if email, subject, err := o.FetchLoginIdentity(t.Context(), "oauth-fixture"); err != nil || email != "user@example.test" || subject != "10001" {
		t.Fatalf("unexpected identity email=%q subject=%q error=%v", email, subject, err)
	}
}

func TestLoginUserInfoRequiresVerifiedEmailAndSubject(t *testing.T) {
	for _, raw := range []string{
		`{"email":"user@example.test","id":"10001","verified_email":false}`,
		`{"email":"user@example.test","verified_email":true}`,
		`{"email":"Example User <user@example.test>","id":"10001","verified_email":true}`,
	} {
		o := NewAntigravityAuth(nil, &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return jsonResponse(raw), nil
		})})
		if email, subject, err := o.FetchLoginIdentity(t.Context(), "mock-access-token"); err == nil || email != "" || subject != "" || strings.Contains(err.Error(), "example.test") {
			t.Fatal("userinfo did not fail with a private diagnostic")
		}
	}
}

func TestBankedQuotaResetAndCompletedOperationReturnInBandErrors(t *testing.T) {
	assertStatus := func(t *testing.T, err error, code int) {
		t.Helper()
		var statusErr *HTTPStatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode() != code {
			t.Fatalf("error = %v, want HTTP %d", err, code)
		}
		if after := statusErr.RetryAfter(); after == nil || *after != 1500*time.Millisecond {
			t.Fatalf("RetryAfter = %v, want 1.5s", after)
		}
	}
	var missing *AntigravityAuth
	if _, err := missing.ClaimBankedQuotaReset(t.Context(), "mock-access-token", "", "project-example", "reset-id", ""); err == nil {
		t.Fatal("nil quota-reset client should fail")
	}
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		resp := jsonResponse(`{"error":{"code":8,"status":"RESOURCE_EXHAUSTED"}}`)
		if strings.HasSuffix(req.URL.Path, ":onboardUser") {
			resp = jsonResponse(`{"done":true,"error":{"code":"14","status":"UNAVAILABLE"}}`)
		}
		resp.Header = make(http.Header)
		resp.Header.Set("Retry-After-Ms", "1500")
		resp.Header.Set("Retry-After", "20")
		return resp, nil
	})}
	o := NewAntigravityAuth(nil, client)
	var noContext context.Context
	if data, err := o.ClaimBankedQuotaReset(noContext, "mock-access-token", "", "project-example", "reset-id", ""); data != nil {
		t.Fatal("in-band reset failure returned a success payload")
	} else {
		assertStatus(t, err, http.StatusTooManyRequests)
	}
	_, errOnboard := o.OnboardUser(t.Context(), "mock-access-token", "free-tier")
	assertStatus(t, errOnboard, http.StatusServiceUnavailable)
}

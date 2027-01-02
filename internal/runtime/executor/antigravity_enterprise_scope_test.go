package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The persisted login record denies a route only for the scope that route
// needs. aicode_scope_granted is about auth/aicode, so it must not block a
// Business AICode route, and a scope record without cloud-platform must not
// block a consumer route.
func TestAntigravityAICodeGrantDenialIsScopeSpecific(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	const consumerOnly = "openid " + antigravity.AICodeScope
	for _, tc := range []struct {
		name       string
		enterprise bool
		metadata   map[string]any
		wantScope  string
		wantDenied string
	}{
		{"business route ignores a consumer-scope denial", true,
			map[string]any{"aicode_scope_granted": false}, antigravity.BusinessAICodeScope, ""},
		{"business route with a recorded cloud-platform grant", true,
			map[string]any{"aicode_scope_granted": false, "scope": "openid " + antigravity.BusinessAICodeScope}, antigravity.BusinessAICodeScope, ""},
		{"business route denied by a scope record without cloud-platform", true,
			map[string]any{"aicode_scope_granted": true, "scope": consumerOnly}, "", "antigravity: credential missing cloud-platform scope"},
		{"consumer route keeps its explicit denial", false,
			map[string]any{"aicode_scope_granted": false, "scope": "openid " + antigravity.BusinessAICodeScope}, "", errAICodeScopeMissing.Error()},
		{"consumer route ignores a missing cloud-platform scope", false,
			map[string]any{"aicode_scope_granted": true, "scope": consumerOnly}, antigravity.AICodeScope, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityAICodeCaches()
			t.Cleanup(resetAntigravityAICodeCaches)
			var exchanges atomic.Int32
			var requestedScope string
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				exchanges.Add(1)
				form, _ := io.ReadAll(req.Body)
				if values, errParse := url.ParseQuery(string(form)); errParse == nil {
					requestedScope = values.Get("scope")
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(aicodeTokenGrantEcho(form, "route-tok"))),
				}, nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			auth := &cliproxyauth.Auth{ID: "scope-" + tc.name, Provider: "antigravity", Metadata: map[string]any{
				"access_token":  "broad-tok",
				"refresh_token": "rt-scope",
				"project_id":    "acme-gemini-prod",
			}}
			if tc.enterprise {
				auth.Metadata["auth_mode"] = antigravity.AuthModeBusinessLicensedEnterprise
			}
			for key, value := range tc.metadata {
				auth.Metadata[key] = value
			}

			token, errToken := NewAntigravityExecutor(&config.Config{}).ensureAICodeAccessToken(ctx, auth)
			if tc.wantDenied != "" {
				sErr, ok := errors.AsType[statusErr](errToken)
				if !ok || sErr.code != http.StatusForbidden || !sErr.credentialScoped || !sErr.aicodeScopeMissing || sErr.msg != tc.wantDenied {
					t.Fatalf("ensureAICodeAccessToken error = %#v, want a credential-scoped denial %q", errToken, tc.wantDenied)
				}
				if got := exchanges.Load(); got != 0 {
					t.Fatalf("a persisted denial must not reach the token endpoint, got %d exchanges", got)
				}
				return
			}
			if errToken != nil || token != "route-tok" {
				t.Fatalf("ensureAICodeAccessToken = (%q, %v), want a minted token", token, errToken)
			}
			if requestedScope != tc.wantScope {
				t.Fatalf("exchange requested scope %q, want %q", requestedScope, tc.wantScope)
			}
		})
	}
}

// The persisted record is only a hint. The exchange itself must be granted the
// exact scope the Business AICode route needs before the token is used.
func TestAntigravityBusinessAICodeExchangeValidatesTheGrantedScope(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"access_token":"consumer-tok","expires_in":3600,"scope":"` + antigravity.AICodeScope + `"}`)),
		}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	auth := &cliproxyauth.Auth{ID: "scope-exchange", Provider: "antigravity", Metadata: map[string]any{
		"access_token":  "broad-tok",
		"refresh_token": "rt-scope",
		"project_id":    "acme-gemini-prod",
		"auth_mode":     antigravity.AuthModeBusinessLicensedEnterprise,
	}}

	token, errToken := NewAntigravityExecutor(&config.Config{}).ensureAICodeAccessToken(ctx, auth)
	if errToken == nil || token != "" {
		t.Fatalf("ensureAICodeAccessToken = (%q, %v), want the wrong-scope grant refused", token, errToken)
	}
	now := antigravityNow()
	for _, scope := range []string{antigravity.BusinessAICodeScope, antigravity.AICodeScope} {
		if cached, ok := getFreshAICodeCachedTokenForScope(antigravityAICodeCacheKey(auth), "", scope, now); ok {
			t.Fatalf("a wrong-scope grant was cached for %q: %q", scope, cached)
		}
	}
}

// CLIProxyAPIHome mints auth/aicode tokens only. A sanitized Home credential,
// which has no refresh token of its own, cannot serve a Business AICode host an
// administrator pinned: the Home token must be neither fetched, cached under
// the Business scope, nor sent.
func TestAntigravityHomeTokenIsRejectedOnPinnedBusinessHost(t *testing.T) {
	origFetcher, origForce := antigravityHomeAICodeTokenFetcher, antigravityHomeAICodeForceRefreshFetcher
	t.Cleanup(func() {
		antigravityHomeAICodeTokenFetcher, antigravityHomeAICodeForceRefreshFetcher = origFetcher, origForce
		resetAntigravityAICodeCaches()
	})
	var homeFetches atomic.Int32
	antigravityHomeAICodeForceRefreshFetcher = nil
	antigravityHomeAICodeTokenFetcher = func(context.Context, string, string, string) (string, int, error) {
		homeFetches.Add(1)
		return "home-aicode-tok", 3600, nil
	}
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		t.Errorf("unexpected upstream request to %s", req.URL.String())
		return nil, errors.New("unexpected upstream request")
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	homeAuth := func(id string, attributes map[string]string) *cliproxyauth.Auth {
		auth := &cliproxyauth.Auth{
			ID: id, Index: "home-idx-" + id, Provider: "antigravity", RegistrationEpoch: 1,
			Attributes: attributes,
			Metadata: map[string]any{
				"access_token":                      "broad-dispatched-tok",
				"project_id":                        "acme-gemini-prod",
				"paid_tier":                         "enterprise-tier",
				"auth_mode":                         antigravity.AuthModeBusinessLicensedEnterprise,
				"cpa_signature_cache_grant":         "home-grant-" + id,
				"cpa_signature_cache_grant_binding": "",
			},
		}
		auth.Metadata["cpa_signature_cache_grant_binding"] = auth.AntigravitySignatureGrant("").Binding
		return auth
	}
	exec := NewAntigravityExecutor(&config.Config{Home: config.HomeConfig{Enabled: true}})
	assertRejected := func(t *testing.T, auth *cliproxyauth.Auth) {
		t.Helper()
		token, errToken := exec.ensureAICodeAccessToken(ctx, auth)
		sErr, ok := errors.AsType[statusErr](errToken)
		if token != "" || !ok || sErr.code != http.StatusForbidden || !sErr.credentialScoped || sErr.msg != errAICodeHomeScopeUnsupported.Error() {
			t.Fatalf("ensureAICodeAccessToken = (%q, %#v), want the Home scope rejection", token, errToken)
		}
		if got := homeFetches.Load(); got != 0 {
			t.Fatalf("Home was asked for a token %d times, want 0", got)
		}
		now := antigravityNow()
		for _, scope := range []string{antigravity.BusinessAICodeScope, antigravity.AICodeScope} {
			if cached, okCached := getFreshAICodeCachedTokenForScope(antigravityAICodeCacheKey(auth), "", scope, now); okCached {
				t.Fatalf("a token was cached for %q: %q", scope, cached)
			}
		}
	}

	t.Run("administrator base_url attribute", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		resetAntigravityAICodeCaches()
		homeFetches.Store(0)
		assertRejected(t, homeAuth("attr", map[string]string{
			"base_url": antigravity.BusinessAICodeAPIEndpoint,
			cliproxyauth.AntigravityModelEnumHomeScopeAttribute: "home-registration-1",
		}))
	})
	t.Run("AICODE_ENDPOINT_URL", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", antigravity.BusinessAICodeAPIEndpoint)
		resetAntigravityAICodeCaches()
		homeFetches.Store(0)
		assertRejected(t, homeAuth("env", map[string]string{
			cliproxyauth.AntigravityModelEnumHomeScopeAttribute: "home-registration-2",
		}))
	})
	// Without the pin the same credential stays on the consumer host, where the
	// Home token is the right one and is cached under its own scope only.
	t.Run("consumer host still uses the Home token", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")
		resetAntigravityAICodeCaches()
		homeFetches.Store(0)
		auth := homeAuth("consumer", map[string]string{cliproxyauth.AntigravityModelEnumHomeScopeAttribute: "home-registration-3"})
		token, errToken := exec.ensureAICodeAccessToken(ctx, auth)
		if errToken != nil || token != "home-aicode-tok" || homeFetches.Load() != 1 {
			t.Fatalf("ensureAICodeAccessToken = (%q, %v) after %d Home fetches, want the Home token from one fetch", token, errToken, homeFetches.Load())
		}
		now := antigravityNow()
		if _, ok := getFreshAICodeCachedTokenForScope(antigravityAICodeCacheKey(auth), "", antigravity.BusinessAICodeScope, now); ok {
			t.Fatal("the Home token must not be served for the Business AICode scope")
		}
		if cached, ok := getFreshAICodeCachedTokenForScope(antigravityAICodeCacheKey(auth), "", antigravity.AICodeScope, now); !ok || cached != "home-aicode-tok" {
			t.Fatalf("Home token cache for auth/aicode = (%q, %v), want the Home token", cached, ok)
		}
	})
}

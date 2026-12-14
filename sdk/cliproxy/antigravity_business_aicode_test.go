package cliproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Business AICode rejects a token limited to the AICode scope, so the catalog
// probe must request, and only accept, the scope of the route it probes.
func TestAcquireAntigravityAICodeAccessTokenForBusinessScope(t *testing.T) {
	if got := antigravity.AICodeTokenScope(helps.IsAntigravityBusinessAICodeHost(antigravity.BusinessAICodeAPIEndpoint)); got != antigravity.BusinessAICodeScope {
		t.Fatalf("Business AICode token scope = %q, want %q", got, antigravity.BusinessAICodeScope)
	}
	if got := antigravity.AICodeTokenScope(helps.IsAntigravityBusinessAICodeHost(antigravity.AICodeAPIEndpoint)); got != antigravity.AICodeScope {
		t.Fatalf("consumer AICode token scope = %q, want %q", got, antigravity.AICodeScope)
	}

	for _, tc := range []struct {
		name         string
		grantedScope string
		wantStatus   sdkauth.AntigravityProbeStatus
		wantToken    string
	}{
		{"granted business scope", antigravity.BusinessAICodeScope, sdkauth.AntigravityProbeStatusSuccess, "business-probe-tok"},
		{"granted the consumer scope instead", antigravity.AICodeScope, sdkauth.AntigravityProbeStatusScopeInsufficient, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(resetAntigravityAICodeProbeCaches)

			var requestedScope string
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestedScope = r.PostFormValue("scope")
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"access_token":"business-probe-tok","expires_in":3600,"scope":"`+tc.grantedScope+`"}`)
			}))
			t.Cleanup(tokenSrv.Close)
			origTokenEP := antigravityAICodeTokenEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

			token, status, _ := acquireAntigravityAICodeAccessTokenForScope(t.Context(), "business-scope-"+tc.name, "rt-business", "direct", antigravity.BusinessAICodeScope, "antigravity/2.36.0")
			if requestedScope != antigravity.BusinessAICodeScope {
				t.Fatalf("requested scope = %q, want %q", requestedScope, antigravity.BusinessAICodeScope)
			}
			if status != tc.wantStatus || token != tc.wantToken {
				t.Fatalf("acquire = (%q, %v), want (%q, %v)", token, status, tc.wantToken, tc.wantStatus)
			}
		})
	}
}

// A credential switched from the consumer route keeps its probe cache key, so
// the token cached for the consumer scope must not be replayed to Business
// AICode, which rejects it and would start the shared scope cooldown.
func TestAcquireAntigravityAICodeAccessTokenIgnoresTokenCachedForAnotherScope(t *testing.T) {
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(resetAntigravityAICodeProbeCaches)

	var requestedScopes []string
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope := r.PostFormValue("scope")
		requestedScopes = append(requestedScopes, scope)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"minted-for-route","expires_in":3600,"scope":"`+scope+`"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

	const credKey = "route-switch-cred"
	antigravityAICodeTokenCacheMu.Lock()
	antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
		accessToken: "consumer-scope-tok",
		expiresAt:   antigravityNowFunc().Add(time.Hour),
	})
	antigravityAICodeTokenCacheMu.Unlock()

	// The consumer route still reads its own cached token.
	if token, status, _ := acquireAntigravityAICodeAccessToken(t.Context(), credKey, "rt-switch", "direct"); token != "consumer-scope-tok" || status != sdkauth.AntigravityProbeStatusSuccess {
		t.Fatalf("consumer acquire = (%q, %v), want the cached consumer token", token, status)
	}
	token, status, errAcquire := acquireAntigravityAICodeAccessTokenForScope(t.Context(), credKey, "rt-switch", "direct", antigravity.BusinessAICodeScope)
	if errAcquire != nil || status != sdkauth.AntigravityProbeStatusSuccess || token != "minted-for-route" {
		t.Fatalf("business acquire = (%q, %v, %v), want a fresh token", token, status, errAcquire)
	}
	if len(requestedScopes) != 1 || requestedScopes[0] != antigravity.BusinessAICodeScope {
		t.Fatalf("requested scopes = %q, want one %q mint", requestedScopes, antigravity.BusinessAICodeScope)
	}
	if isAntigravityAICodeScopeCooldown(credKey, antigravityNowFunc()) {
		t.Fatal("route switch must not start the scope cooldown")
	}
	// The business token is reused for the business route.
	if cached, _, _ := acquireAntigravityAICodeAccessTokenForScope(t.Context(), credKey, "rt-switch", "direct", antigravity.BusinessAICodeScope); cached != "minted-for-route" || len(requestedScopes) != 1 {
		t.Fatalf("second business acquire = %q after %d mints, want the cached business token", cached, len(requestedScopes))
	}
}

// Business fetchConfig requires the licence tier. The probe reads the licence
// first so a tier that changed after login does not deny the catalog.
func TestAntigravityBusinessProbeLicensesUseLiveTier(t *testing.T) {
	enterprise := func(attrs map[string]string) *coreauth.Auth {
		return &coreauth.Auth{Provider: "antigravity", Attributes: attrs, Metadata: map[string]any{
			"auth_mode":  antigravity.AuthModeBusinessLicensedEnterprise,
			"project_id": "acme-gemini-prod",
			"paid_tier":  "tier-at-login",
		}}
	}
	request := func(baseURL string) sdkauth.AICodeProbeRequest {
		return sdkauth.AICodeProbeRequest{BaseURL: baseURL, QuotaProject: "acme-gemini-prod", UserTier: "tier-at-login"}
	}
	live := &sdkauth.AICodeLicensesResponse{Licenses: []sdkauth.AICodeLicense{{ProjectID: "acme-gemini-prod", UserTier: "tier-after-change"}}}
	fetchLive := func(context.Context, sdkauth.AICodeProbeRequest) (*sdkauth.AICodeLicensesResponse, sdkauth.AntigravityProbeStatus, error) {
		return live, sdkauth.AntigravityProbeStatusSuccess, nil
	}

	licenses, tier := antigravityBusinessProbeLicenses(t.Context(), enterprise(nil), request(antigravity.BusinessAICodeAPIEndpoint), fetchLive)
	if licenses != live || tier != "tier-after-change" {
		t.Fatalf("business probe = (%v, %q), want the live licences and tier-after-change", licenses, tier)
	}

	// An operator's tier attribute still outranks the live licence.
	pinned := enterprise(map[string]string{"paid_tier": "tier-pinned"})
	if _, tier = antigravityBusinessProbeLicenses(t.Context(), pinned, request(antigravity.BusinessAICodeAPIEndpoint), fetchLive); tier != "tier-pinned" {
		t.Fatalf("tier with an operator attribute = %q, want tier-pinned", tier)
	}

	// A failed lookup keeps the stored tier and lets fetchConfig report its own error.
	fetchDenied := func(context.Context, sdkauth.AICodeProbeRequest) (*sdkauth.AICodeLicensesResponse, sdkauth.AntigravityProbeStatus, error) {
		return nil, sdkauth.AntigravityProbeStatusForbidden, errors.New("denied")
	}
	if licenses, tier = antigravityBusinessProbeLicenses(t.Context(), enterprise(nil), request(antigravity.BusinessAICodeAPIEndpoint), fetchDenied); licenses != nil || tier != "tier-at-login" {
		t.Fatalf("failed lookup = (%v, %q), want no licences and the stored tier", licenses, tier)
	}

	// Consumer hosts never spend a licence request before fetchConfig.
	fetchUnexpected := func(context.Context, sdkauth.AICodeProbeRequest) (*sdkauth.AICodeLicensesResponse, sdkauth.AntigravityProbeStatus, error) {
		t.Fatal("licences fetched before fetchConfig on a consumer host")
		return nil, sdkauth.AntigravityProbeStatusTransientError, nil
	}
	if licenses, tier = antigravityBusinessProbeLicenses(t.Context(), enterprise(nil), request(antigravity.AICodeAPIEndpoint), fetchUnexpected); licenses != nil || tier != "tier-at-login" {
		t.Fatalf("consumer host = (%v, %q), want no licences and the stored tier", licenses, tier)
	}
}

// Business AICode binds the licence location in the request path, so a catalog
// cached or in flight for one location must not be accepted for another.
func TestAntigravityCapabilityRouteIdentityIncludesBusinessLicenseLocation(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	const mode = internalconfig.AntigravityAICodeEndpointModeV1Alpha
	enterprise := func(location string) *coreauth.Auth {
		return &coreauth.Auth{ID: "enterprise-location", Provider: "antigravity", Metadata: map[string]any{
			"auth_mode":        antigravity.AuthModeBusinessLicensedEnterprise,
			"project_id":       "acme-gemini-prod",
			"refresh_token":    "rt-location",
			"license_location": location,
		}}
	}
	key := func(auth *coreauth.Auth) string {
		return antigravityCapabilityKeyForRouteWithAICode(auth, "https://endpoint.example", "direct", "antigravity/2.36.0", mode)
	}
	fingerprint := func(auth *coreauth.Auth) string {
		return antigravityCapabilityRouteFingerprintWithAICode(auth, "direct", "antigravity/2.36.0", mode)
	}
	if key(enterprise("global")) == key(enterprise("europe")) {
		t.Fatal("capability key is the same for two licence locations")
	}
	if fingerprint(enterprise("global")) == fingerprint(enterprise("europe")) {
		t.Fatal("capability route fingerprint is the same for two licence locations")
	}
	if antigravitySnapshotRouteFingerprint(enterprise("global"), mode) == antigravitySnapshotRouteFingerprint(enterprise("europe"), mode) {
		t.Fatal("snapshot route fingerprint is the same for two licence locations")
	}
	// An unset location is the global location, not a third route.
	if key(enterprise("")) != key(enterprise("global")) || fingerprint(enterprise("")) != fingerprint(enterprise("global")) {
		t.Fatal("an unset licence location must identify the global route")
	}
}

// A denial of the consumer AICode scope must not block the cloud-platform token
// of the same credential once it routes to Business AICode.
func TestAntigravityAICodeProbeCredentialKeyPartitionsBusinessScope(t *testing.T) {
	t.Setenv("AICODE_ENDPOINT_URL", "")
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(resetAntigravityAICodeProbeCaches)

	credential := func(mode string) *coreauth.Auth {
		meta := map[string]any{"refresh_token": "rt-shared", "project_id": "acme-gemini-prod"}
		if mode != "" {
			meta["auth_mode"] = mode
		}
		return &coreauth.Auth{ID: "route-switch", Provider: "antigravity", RegistrationEpoch: 3, Metadata: meta}
	}
	consumerKey := antigravityAICodeProbeCredentialKey(credential(""), "rt-shared")
	businessKey := antigravityAICodeProbeCredentialKey(credential(antigravity.AuthModeBusinessLicensedEnterprise), "rt-shared")
	if consumerKey == "" || businessKey == "" || consumerKey == businessKey {
		t.Fatalf("keys = (%q, %q), want two distinct non-empty keys", consumerKey, businessKey)
	}

	now := antigravityNowFunc()
	markAntigravityAICodeScopeInsufficient(consumerKey, now)
	if !isAntigravityAICodeScopeCooldown(consumerKey, now) {
		t.Fatal("consumer scope denial did not start its cooldown")
	}
	if isAntigravityAICodeScopeCooldown(businessKey, now) {
		t.Fatal("consumer scope denial started the Business scope cooldown")
	}
	guard, cooldownActive := helps.BeginAntigravityAICodeTokenExchange(businessKey, now)
	if cooldownActive {
		t.Fatal("Business token exchange was blocked by the consumer scope cooldown")
	}
	guard.Finish()
}

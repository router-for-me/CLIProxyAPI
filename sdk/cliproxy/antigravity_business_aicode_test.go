package cliproxy

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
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

			token, status, _ := acquireAntigravityAICodeAccessTokenForScope(t.Context(), "business-scope-"+tc.name, "rt-business", "direct", nil, antigravity.BusinessAICodeScope, "antigravity/2.36.0")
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
	token, status, errAcquire := acquireAntigravityAICodeAccessTokenForScope(t.Context(), credKey, "rt-switch", "direct", nil, antigravity.BusinessAICodeScope)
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
	if cached, _, _ := acquireAntigravityAICodeAccessTokenForScope(t.Context(), credKey, "rt-switch", "direct", nil, antigravity.BusinessAICodeScope); cached != "minted-for-route" || len(requestedScopes) != 1 {
		t.Fatalf("second business acquire = %q after %d mints, want the cached business token", cached, len(requestedScopes))
	}
}

// Business fetchConfig requires the licence tier. The probe reads the licence
// first so a tier that changed after login does not deny the catalog.
func TestAntigravityBusinessProbeTierUsesLiveLicence(t *testing.T) {
	enterprise := func(attrs map[string]string) *coreauth.Auth {
		return &coreauth.Auth{Provider: "antigravity", Attributes: attrs, Metadata: map[string]any{
			"auth_mode":  antigravity.AuthModeBusinessLicensedEnterprise,
			"project_id": "acme-gemini-prod",
			"paid_tier":  "tier-at-login",
		}}
	}
	live := &sdkauth.AICodeLicensesResponse{Licenses: []sdkauth.AICodeLicense{{ProjectID: "acme-gemini-prod", UserTier: "tier-after-change"}}}

	licenses, tier := antigravityBusinessProbeTier(enterprise(nil), "tier-at-login", live, sdkauth.AntigravityProbeStatusSuccess, nil)
	if licenses != live || tier != "tier-after-change" {
		t.Fatalf("business probe = (%v, %q), want the live licences and tier-after-change", licenses, tier)
	}

	// An operator's tier attribute still outranks the live licence.
	pinned := enterprise(map[string]string{"paid_tier": "tier-pinned"})
	if _, tier = antigravityBusinessProbeTier(pinned, "tier-pinned", live, sdkauth.AntigravityProbeStatusSuccess, nil); tier != "tier-pinned" {
		t.Fatalf("tier with an operator attribute = %q, want tier-pinned", tier)
	}

	// A failed lookup keeps the stored tier and lets fetchConfig report its own error.
	for _, failed := range []struct {
		licenses *sdkauth.AICodeLicensesResponse
		status   sdkauth.AntigravityProbeStatus
		err      error
	}{
		{nil, sdkauth.AntigravityProbeStatusForbidden, errors.New("denied")},
		{nil, sdkauth.AntigravityProbeStatusTransientError, sdkauth.ErrAICodeNoLicenseForProject},
		{nil, sdkauth.AntigravityProbeStatusSuccess, nil},
	} {
		if licenses, tier = antigravityBusinessProbeTier(enterprise(nil), "tier-at-login", failed.licenses, failed.status, failed.err); licenses != nil || tier != "tier-at-login" {
			t.Fatalf("failed lookup (%v, %v) = (%v, %q), want no licences and the stored tier", failed.status, failed.err, licenses, tier)
		}
	}
}

// businessProbeUpstream serves the token endpoint and Business AICode for a
// full control-plane probe and records the order of the calls it receives.
type businessProbeUpstream struct {
	mu          sync.Mutex
	calls       []string
	tokens      []string
	licences    func(bearer string) (int, string)
	fetchConfig func(bearer, body string) (int, string)
}

func (u *businessProbeUpstream) record(call string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls = append(u.calls, call)
}

func (u *businessProbeUpstream) recorded() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.calls...)
}

// install points the probe at this upstream. The probe is given no HTTP client,
// so its Business AICode requests go through http.DefaultTransport.
func (u *businessProbeUpstream) install(t *testing.T) {
	t.Helper()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(resetAntigravityAICodeProbeCaches)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		minted := "business-tok-" + strconv.Itoa(len(u.tokens)+1)
		u.tokens = append(u.tokens, minted)
		u.calls = append(u.calls, "token "+r.PostFormValue("scope"))
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"`+minted+`","expires_in":3600,"scope":"`+antigravity.BusinessAICodeScope+`"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

	origTransport := http.DefaultTransport
	http.DefaultTransport = antigravityReviewTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "businessaicode.googleapis.com" {
			t.Errorf("unexpected upstream request to %s", r.URL.String())
			return nil, errors.New("unexpected upstream request")
		}
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		var body string
		if r.Body != nil {
			raw, _ := io.ReadAll(r.Body)
			body = string(raw)
		}
		status, payload := http.StatusNotFound, `{}`
		switch {
		case strings.HasSuffix(r.URL.Path, ":fetchLicenses"):
			u.record("fetchLicenses " + bearer)
			status, payload = u.licences(bearer)
		case strings.HasSuffix(r.URL.Path, ":fetchConfig"):
			tier := ojson.GetBytesNoCopy([]byte(body), "entitlement.userTier").String()
			if tier == "" {
				tier = r.URL.Query().Get("entitlement.userTier")
			}
			u.record("fetchConfig " + bearer + " tier=" + tier)
			status, payload = u.fetchConfig(bearer, tier)
		default:
			t.Errorf("unexpected Business AICode path %s", r.URL.Path)
		}
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(payload)),
			Request:    r,
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = origTransport })
}

// The licence is the first Business AICode request of a probe, so it is the one
// that meets an expired cached token. Its 401 must spend the probe's single
// token refresh and read the licence again, so fetchConfig is sent the live
// tier with the fresh token instead of the tier stored at login.
func TestAntigravityBusinessProbeRetriesLicenceLookupAfter401(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	const (
		credential = "enterprise-licence-401"
		refresh    = "rt-licence-401"
		expired    = "expired-business-tok"
		licences   = `{"licenses":[{"userTier":"tier-after-change","projectId":"acme-gemini-prod","location":"europe"}]}`
	)
	upstream := &businessProbeUpstream{
		licences: func(bearer string) (int, string) {
			if bearer == expired {
				return http.StatusUnauthorized, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`
			}
			return http.StatusOK, licences
		},
		fetchConfig: func(bearer, tier string) (int, string) {
			if bearer == expired || tier != "tier-after-change" {
				return http.StatusForbidden, `{"error":{"code":403,"status":"PERMISSION_DENIED"}}`
			}
			return http.StatusOK, `{
				"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-business"]}},
				"experimentConfig": {"experimentFlags": [{"name": "use-jetski-endpoint", "boolValue": true}]},
				"availableExperiences": [{"name": "exp-business", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
			}`
		},
	}
	upstream.install(t)

	auth := &coreauth.Auth{ID: credential, Provider: "antigravity", Metadata: map[string]any{
		"auth_mode":        antigravity.AuthModeBusinessLicensedEnterprise,
		"project_id":       "acme-gemini-prod",
		"paid_tier":        "tier-at-login",
		"license_location": "europe",
		"refresh_token":    refresh,
	}}
	// The cached token expired upstream while the cache still holds it.
	antigravityAICodeTokenCacheMu.Lock()
	antigravityAICodeTokenCache.Set(antigravityAICodeProbeCredentialKey(auth, refresh), antigravityAICodeProbeTokenEntry{
		accessToken: expired,
		scope:       antigravity.BusinessAICodeScope,
		expiresAt:   antigravityNowFunc().Add(time.Hour),
	})
	antigravityAICodeTokenCacheMu.Unlock()

	svc := &Service{cfg: &internalconfig.Config{}}
	cfgResp, licResp, _, outcome, licOutcome := svc.probeAntigravityAICodeControlPlane(t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeV1Alpha, "", "antigravity/2.36.0")

	// One refresh, the licence read again with the fresh token, then fetchConfig
	// with the live tier. The licence already read is not fetched a third time.
	want := []string{
		"fetchLicenses " + expired,
		"token " + antigravity.BusinessAICodeScope,
		"fetchLicenses business-tok-1",
		"fetchConfig business-tok-1 tier=tier-after-change",
	}
	if got := upstream.recorded(); !slices.Equal(got, want) {
		t.Fatalf("probe calls = %q, want %q", got, want)
	}
	if outcome != antigravityAICodeProbeSuccess || licOutcome != antigravityAICodeLicenseSuccess || cfgResp == nil || licResp == nil {
		t.Fatalf("probe outcome = (probe=%v, licence=%v, cfg=%v, licences=%v), want success with both responses", outcome, licOutcome, cfgResp != nil, licResp != nil)
	}
	if got := licResp.PrimaryUserTier(); got != "tier-after-change" {
		t.Fatalf("published licence tier = %q, want tier-after-change", got)
	}
}

// The refresh budget is shared: a licence lookup that is still unauthorized
// after the one refresh does not earn fetchConfig a second one.
func TestAntigravityBusinessProbeSpendsOneRefreshAcrossLicenceAndConfig(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	unauthorized := func() (int, string) {
		return http.StatusUnauthorized, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`
	}
	upstream := &businessProbeUpstream{
		licences:    func(string) (int, string) { return unauthorized() },
		fetchConfig: func(string, string) (int, string) { return unauthorized() },
	}
	upstream.install(t)

	auth := &coreauth.Auth{ID: "enterprise-licence-401-twice", Provider: "antigravity", Metadata: map[string]any{
		"auth_mode":     antigravity.AuthModeBusinessLicensedEnterprise,
		"project_id":    "acme-gemini-prod",
		"paid_tier":     "tier-at-login",
		"refresh_token": "rt-licence-401-twice",
	}}
	svc := &Service{cfg: &internalconfig.Config{}}
	_, _, _, outcome, _ := svc.probeAntigravityAICodeControlPlane(t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeV1Alpha, "", "antigravity/2.36.0")
	if outcome != antigravityAICodeProbeAuthError {
		t.Fatalf("probe outcome = %v, want an auth error", outcome)
	}
	want := []string{
		"token " + antigravity.BusinessAICodeScope,
		"fetchLicenses business-tok-1",
		"token " + antigravity.BusinessAICodeScope,
		"fetchLicenses business-tok-2",
		"fetchConfig business-tok-2 tier=tier-at-login",
	}
	if got := upstream.recorded(); !slices.Equal(got, want) {
		t.Fatalf("probe calls = %q, want %q", got, want)
	}
}

// A Business response may carry only an account-wide tier, which the login
// accepts. The catalog probe must read the same shape, so a changed entitlement
// reaches fetchConfig instead of the tier stored at login.
func TestAntigravityBusinessProbeUsesAccountWideLicenceTier(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	upstream := &businessProbeUpstream{
		licences: func(string) (int, string) { return http.StatusOK, `{"userTier":"tier-account-wide"}` },
		fetchConfig: func(_, tier string) (int, string) {
			if tier != "tier-account-wide" {
				return http.StatusForbidden, `{"error":{"code":403,"status":"PERMISSION_DENIED"}}`
			}
			return http.StatusOK, `{
				"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-business"]}},
				"experimentConfig": {"experimentFlags": [{"name": "use-jetski-endpoint", "boolValue": true}]},
				"availableExperiences": [{"name": "exp-business", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
			}`
		},
	}
	upstream.install(t)

	auth := &coreauth.Auth{ID: "enterprise-account-wide", Provider: "antigravity", Metadata: map[string]any{
		"auth_mode":     antigravity.AuthModeBusinessLicensedEnterprise,
		"project_id":    "acme-gemini-prod",
		"paid_tier":     "tier-at-login",
		"refresh_token": "rt-account-wide",
	}}
	svc := &Service{cfg: &internalconfig.Config{}}
	cfgResp, licResp, _, outcome, licOutcome := svc.probeAntigravityAICodeControlPlane(t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeV1Alpha, "", "antigravity/2.36.0")

	want := []string{
		"token " + antigravity.BusinessAICodeScope,
		"fetchLicenses business-tok-1",
		"fetchConfig business-tok-1 tier=tier-account-wide",
	}
	if got := upstream.recorded(); !slices.Equal(got, want) {
		t.Fatalf("probe calls = %q, want %q", got, want)
	}
	if outcome != antigravityAICodeProbeSuccess || licOutcome != antigravityAICodeLicenseSuccess || cfgResp == nil || licResp == nil {
		t.Fatalf("probe outcome = (probe=%v, licence=%v, cfg=%v, licences=%v), want success with both responses", outcome, licOutcome, cfgResp != nil, licResp != nil)
	}
	if got := licResp.PrimaryUserTier(); got != "tier-account-wide" {
		t.Fatalf("published licence tier = %q, want tier-account-wide", got)
	}
}

// The login skips a free tier that precedes the paid licence. The catalog probe
// must select the same licence: a selected free tier is refused as an
// entitlement, and fetchConfig would be sent the tier stored at login instead of
// the one the account holds now.
func TestAntigravityBusinessProbeSkipsFreeLicenceTier(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	upstream := &businessProbeUpstream{
		licences: func(string) (int, string) {
			return http.StatusOK, `{"licenses":[{"userTier":"free-tier"},{"userTier":"tier-after-change"}]}`
		},
		fetchConfig: func(_, tier string) (int, string) {
			if tier != "tier-after-change" {
				return http.StatusForbidden, `{"error":{"code":403,"status":"PERMISSION_DENIED"}}`
			}
			return http.StatusOK, `{
				"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-business"]}},
				"experimentConfig": {"experimentFlags": [{"name": "use-jetski-endpoint", "boolValue": true}]},
				"availableExperiences": [{"name": "exp-business", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
			}`
		},
	}
	upstream.install(t)

	auth := &coreauth.Auth{ID: "enterprise-free-before-paid", Provider: "antigravity", Metadata: map[string]any{
		"auth_mode":     antigravity.AuthModeBusinessLicensedEnterprise,
		"project_id":    "acme-gemini-prod",
		"paid_tier":     "tier-at-login",
		"refresh_token": "rt-free-before-paid",
	}}
	svc := &Service{cfg: &internalconfig.Config{}}
	cfgResp, licResp, _, outcome, licOutcome := svc.probeAntigravityAICodeControlPlane(t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeV1Alpha, "", "antigravity/2.36.0")

	want := []string{
		"token " + antigravity.BusinessAICodeScope,
		"fetchLicenses business-tok-1",
		"fetchConfig business-tok-1 tier=tier-after-change",
	}
	if got := upstream.recorded(); !slices.Equal(got, want) {
		t.Fatalf("probe calls = %q, want %q", got, want)
	}
	if outcome != antigravityAICodeProbeSuccess || licOutcome != antigravityAICodeLicenseSuccess || cfgResp == nil || licResp == nil {
		t.Fatalf("probe outcome = (probe=%v, licence=%v, cfg=%v, licences=%v), want success with both responses", outcome, licOutcome, cfgResp != nil, licResp != nil)
	}
	if got := licResp.PrimaryUserTier(); got != "tier-after-change" || len(licResp.Licenses) != 1 {
		t.Fatalf("published licence = (%q, %d entries), want only tier-after-change", got, len(licResp.Licenses))
	}
}

// The catalog treats a credential as scope-denied only for the scope its route
// needs: aicode_scope_granted=false does not deny a Business AICode route.
func TestAntigravityCatalogScopeDeniedIsScopeSpecific(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	const mode = internalconfig.AntigravityAICodeEndpointModeV1Alpha
	credential := func(enterprise bool, metadata map[string]any) *coreauth.Auth {
		auth := &coreauth.Auth{Provider: "antigravity", Metadata: map[string]any{"project_id": "acme-gemini-prod"}}
		if enterprise {
			auth.Metadata["auth_mode"] = antigravity.AuthModeBusinessLicensedEnterprise
		}
		for key, value := range metadata {
			auth.Metadata[key] = value
		}
		return auth
	}
	consumerOnly := "openid " + antigravity.AICodeScope
	for _, tc := range []struct {
		name string
		auth *coreauth.Auth
		want bool
	}{
		{"business route, consumer scope denied", credential(true, map[string]any{"aicode_scope_granted": false}), false},
		{"business route, scope record lacks cloud-platform", credential(true, map[string]any{"aicode_scope_granted": true, "scope": consumerOnly}), true},
		{"consumer route, explicit denial", credential(false, map[string]any{"aicode_scope_granted": false}), true},
		{"consumer route, granted without cloud-platform", credential(false, map[string]any{"aicode_scope_granted": true, "scope": consumerOnly}), false},
	} {
		if got := coreauth.AntigravityCatalogScopeDenied(tc.auth, mode); got != tc.want {
			t.Errorf("%s: AntigravityCatalogScopeDenied = %v, want %v", tc.name, got, tc.want)
		}
		if coreauth.AntigravityCatalogScopeDenied(tc.auth, internalconfig.AntigravityAICodeEndpointModeV1Internal) {
			t.Errorf("%s: v1internal mode never reports an AICode scope denial", tc.name)
		}
	}

	// An administrator endpoint that fronts Business AICode under another domain
	// is executed with the cloud-platform scope, so the catalog judges it by that
	// scope too instead of by aicode_scope_granted.
	const proxied = "https://businessaicode.proxy.example"
	t.Setenv("AICODE_ENDPOINT_URL", proxied)
	executionScope := antigravity.AICodeTokenScope(helps.IsAntigravityBusinessAICodeHost(proxied))
	usable := credential(true, map[string]any{"aicode_scope_granted": false, "scope": "openid " + antigravity.BusinessAICodeScope})
	if got := coreauth.AntigravityAICodeTokenScope(usable); got != executionScope || got != antigravity.BusinessAICodeScope {
		t.Fatalf("catalog token scope = %q, execution token scope = %q, want cloud-platform for both", got, executionScope)
	}
	if coreauth.AntigravityCatalogScopeDenied(usable, mode) {
		t.Error("proxied business host: a cloud-platform credential must not be scope-denied")
	}
	if !coreauth.AntigravityCatalogScopeDenied(credential(true, map[string]any{"aicode_scope_granted": true, "scope": consumerOnly}), mode) {
		t.Error("proxied business host: a credential without cloud-platform must be scope-denied")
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

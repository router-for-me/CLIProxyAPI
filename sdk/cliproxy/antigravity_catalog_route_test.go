package cliproxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
)

func TestAutoAntigravityLicenseProbeFollowsCatalogRoute(t *testing.T) {
	for _, tc := range []struct {
		name        string
		routeFlag   string
		denyLegacy  bool
		wantLicense bool
	}{
		{name: "verified legacy"},
		{name: "denied legacy", denyLegacy: true},
		{name: "jetski", routeFlag: "use-aicode-jetski-endpoint", wantLicense: true},
		{name: "migration", routeFlag: "enable-inference-traffic-migration", wantLicense: true},
		{name: "preprod", routeFlag: "use-aicode-preprod-endpoint", wantLicense: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(resetAntigravityAICodeProbeCaches)
			var licenseCalls atomic.Int32
			alpha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case sdkauth.AntigravityAICodeFetchConfigPath:
					extra := ""
					if tc.routeFlag != "" {
						extra = fmt.Sprintf(`,{"name":%q,"boolValue":true}`, tc.routeFlag)
					}
					_, _ = fmt.Fprintf(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-fetch-licenses","boolValue":true}%s]},"agySurfaceConfig":{"agentExperiences":{"experienceNames":["example"]}},"availableExperiences":[{"name":"example","model":{"modelId":"alpha-model"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}]}`, extra)
				case sdkauth.AntigravityAICodeFetchLicensesPath:
					licenseCalls.Add(1)
					w.WriteHeader(http.StatusForbidden)
				default:
					t.Errorf("unexpected AICode request: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(alpha.Close)
			t.Setenv("AICODE_ENDPOINT_URL", alpha.URL)
			legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.denyLegacy {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				_, _ = fmt.Fprint(w, `{"models":{"legacy-model":{}}}`)
			}))
			t.Cleanup(legacy.Close)
			token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, `{"access_token":"alpha-token","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
			}))
			t.Cleanup(token.Close)
			old := antigravityAICodeTokenEndpoint
			antigravityAICodeTokenEndpoint = token.URL
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = old })
			auth := antigravityTestAuth("auto-license-"+tc.name, legacy.URL)
			auth.Metadata["refresh_token"] = "fixture-grant"
			svc := &Service{cfg: &config.Config{}}
			got := svc.probeAntigravityModelCapabilityHints(t.Context(), auth, svc.cfg, config.AntigravityAICodeEndpointModeAuto,
				[]string{legacy.URL}, "direct", "broad-token", "catalog-test", "cache", "route", "snapshot")
			if calls := licenseCalls.Load(); (calls == 1) != tc.wantLicense || calls > 1 {
				t.Fatalf("fetchLicenses calls = %d, want call = %t", calls, tc.wantLicense)
			}
			if tc.denyLegacy || tc.wantLicense {
				if got.status != sdkauth.AntigravityProbeStatusForbidden || got.hints.ModelIDs != nil {
					t.Fatalf("denial must not yield a catalog: %+v", got)
				}
				return
			}
			if _, ok := got.hints.ModelIDs["legacy-model"]; !ok || len(got.hints.ModelIDs) != 1 || got.status != sdkauth.AntigravityProbeStatusSuccess || got.hints.aicodeUserTier != "" || !got.hints.aicodeFlagsLoaded {
				t.Fatalf("expected only verified legacy models and no license tier: %+v", got)
			}
		})
	}
}

func TestExplicitAntigravityCatalogPrefersV1AlphaWithoutPolicyFallback(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		body         string
		legacyStatus int
		legacyBody   string
		wantLegacy   bool
		wantCatalog  string
		atLicenses   bool
		wantRetain   bool
	}{
		{name: "success", status: 200, body: `{"availableExperiences":[{"name":"example","model":{"modelId":"alpha-model"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}],"agySurfaceConfig":{"agentExperiences":{"defaultExperience":"example"}}}`},
		{name: "unauthorized", status: 401},
		{name: "scope denied", status: 403, body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`},
		{name: "licenses denied", status: 403, atLicenses: true},
		{name: "forbidden", status: 403},
		{name: "location", status: 403, body: `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE"}]}}`},
		{name: "quota", status: 429},
		{name: "unsupported with verified legacy catalog", status: 405, legacyStatus: 200, legacyBody: `{"models":{"legacy-model":{}}}`, wantLegacy: true, wantCatalog: "legacy-model"},
		{name: "unsupported with unavailable legacy catalog", status: 405, legacyStatus: 503, wantLegacy: true},
		{name: "unsupported with capability-only legacy response", status: 405, legacyStatus: 200, legacyBody: `{"webSearchModelIds":["legacy-model"]}`, wantLegacy: true},
		{name: "unimplemented", status: 501, legacyStatus: 200, legacyBody: `{"models":{"legacy-model":{}}}`, wantLegacy: true, wantCatalog: "legacy-model"},
		{name: "transient", status: 503, wantRetain: true},
		{name: "not found", status: 404, wantRetain: true},
		{name: "malformed unsupported", status: 405, body: `{"error":{"status":false}}`, wantRetain: true},
		{name: "malformed catalog", status: 200, body: `{"availableExperiences":{}}`, wantRetain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(resetAntigravityAICodeProbeCaches)
			var alphaCalls, legacyCalls atomic.Int32
			alpha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Authorization"); got != "Bearer alpha-token" {
					t.Error("unexpected AICode credential")
				}
				if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
					if tc.atLicenses {
						w.WriteHeader(tc.status)
						return
					}
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"test-tier"}]}`)
					return
				}
				alphaCalls.Add(1)
				if tc.atLicenses {
					_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["test"]}},"availableExperiences":[{"name":"test","model":{"modelId":"alpha-model"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}]}`)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(alpha.Close)
			t.Setenv("AICODE_ENDPOINT_URL", alpha.URL)
			legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if alphaCalls.Load() == 0 {
					t.Error("legacy probe ran before v1alpha")
				}
				if got := r.Header.Get("Authorization"); got != "Bearer broad-token" {
					t.Error("unexpected legacy credential")
				}
				legacyCalls.Add(1)
				w.WriteHeader(tc.legacyStatus)
				_, _ = fmt.Fprint(w, tc.legacyBody)
			}))
			t.Cleanup(legacy.Close)
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprint(w, `{"access_token":"alpha-token","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
			}))
			t.Cleanup(tokenSrv.Close)
			old := antigravityAICodeTokenEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = old })
			auth := antigravityTestAuth("catalog-order-"+tc.name, legacy.URL)
			auth.Metadata["refresh_token"] = "fixture-grant"
			svc := &Service{cfg: &config.Config{}}
			got := svc.probeAntigravityModelCapabilityHints(t.Context(), auth, svc.cfg, config.AntigravityAICodeEndpointModeV1Alpha,
				[]string{legacy.URL}, "direct", "broad-token", "catalog-test", "cache", "route", "snapshot")
			if alphaCalls.Load() == 0 || (legacyCalls.Load() == 1) != tc.wantLegacy || legacyCalls.Load() > 1 {
				t.Fatalf("calls alpha=%d legacy=%d", alphaCalls.Load(), legacyCalls.Load())
			}
			switch {
			case tc.wantCatalog != "":
				if _, ok := got.hints.ModelIDs[tc.wantCatalog]; !ok {
					t.Fatalf("missing supported legacy catalog: %+v", got)
				}
			case tc.wantRetain:
				if got.hints.strictAICodeDenial || got.status != sdkauth.AntigravityProbeStatusTransientError || got.hints.ModelIDs != nil {
					t.Fatalf("transient probe must not replace or invalidate its verified cache: %+v", got)
				}
			case tc.status == 200:
				if _, ok := got.hints.ModelIDs["alpha-model"]; !ok || got.hints.aicodeCatalogEndpoint == "" || got.hints.aicodeUserTier != "test-tier" {
					t.Fatalf("missing v1alpha catalog bound to its verified endpoint: %+v", got)
				}
			default:
				if !got.hints.strictAICodeDenial || got.hints.ModelIDs != nil {
					t.Fatalf("failed to reject denied catalog: %+v", got)
				}
			}
		})
	}
}

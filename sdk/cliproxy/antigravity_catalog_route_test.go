package cliproxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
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
		{name: "rate limited", status: 429, wantRetain: true},
		{name: "licenses rate limited", status: 429, atLicenses: true, wantRetain: true},
		{name: "strict 429 denial", status: 429, body: `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_SUSPENDED"}]}}`},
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

func TestAntigravityTransient429PreservesPublishedCatalogAndKVSnapshot(t *testing.T) {
	for _, mode := range []string{
		config.AntigravityAICodeEndpointModeAuto,
		config.AntigravityAICodeEndpointModeV1Alpha,
	} {
		t.Run(mode, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(func() {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
			})

			kvPath := filepath.Join(t.TempDir(), "transient-429-"+mode+".db")
			if errConfigure := kvstore.ConfigureLocal(true, kvPath); errConfigure != nil {
				t.Fatalf("ConfigureLocal() error = %v", errConfigure)
			}
			t.Cleanup(func() {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Errorf("ShutdownLocal() error = %v", errShutdown)
				}
			})

			t.Setenv("USE_AICODE", "")
			currentTime := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
			origNow := antigravityNowFunc
			antigravityNowFunc = func() time.Time { return currentTime }
			t.Cleanup(func() { antigravityNowFunc = origNow })

			var return429 atomic.Bool
			var tierVersion atomic.Int32
			tierVersion.Store(1)

			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"access_token":"aicode-429-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
			}))
			t.Cleanup(tokenSrv.Close)

			alphaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if return429.Load() {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = fmt.Fprint(w, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota temporarily exhausted"}}`)
					return
				}
				if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
					_, _ = fmt.Fprintf(w, `{"licenses":[{"userTier":"tier-v%d"}]}`, tierVersion.Load())
					return
				}
				_, _ = fmt.Fprint(w, `{
					"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-429-verified"]}},
					"experimentConfig": {"experimentFlags": [
						{"name": "use-aicode-jetski-endpoint", "boolValue": true},
						{"name": "use-aicode-fetch-licenses", "boolValue": true}
					]},
					"availableExperiences": [{
						"name": "exp-429-verified",
						"model": {"modelId": "gemini-3-flash"},
						"surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}
					}]
				}`)
			}))
			t.Cleanup(alphaSrv.Close)
			t.Setenv("AICODE_ENDPOINT_URL", alphaSrv.URL)

			legacySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{}}}`)
			}))
			t.Cleanup(legacySrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

			manager := coreauth.NewManager(nil, nil, nil)
			cfg := &config.Config{}
			cfg.Antigravity.AICodeEndpointMode = mode
			svc := &Service{cfg: cfg, coreManager: manager}

			cred := antigravityTestAuth("transient-429-"+mode, legacySrv.URL)
			cred.Metadata["refresh_token"] = "refresh-transient-429-" + mode
			auth, errReg := manager.Register(t.Context(), cred)
			if errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

			// Phase 1: Establish verified AICode catalog, published registry models, and KV snapshot.
			svc.registerModelsForAuth(t.Context(), auth)
			svc.WaitAntigravityProbes()

			if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
				t.Fatalf("Phase 1 did not publish gemini-3-flash")
			}
			sel1 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
			if sel1.AICodeExperience != "exp-429-verified" || !sel1.AICodeJetskiEnabled || sel1.AICodeUserTier != "tier-v1" || !sel1.AICodeFlagsLoaded {
				t.Fatalf("Phase 1 selection = %+v", sel1)
			}

			key := svc.antigravityCapabilityKey(auth)
			expireCache := func() {
				antigravityCapabilityMu.Lock()
				entry := antigravityCapabilityCache[key]
				entry.expiresAt = time.Time{}
				antigravityCapabilityCache[key] = entry
				antigravityCapabilityMu.Unlock()
			}

			// Phase 2: A transient HTTP 429 during refresh must preserve the verified catalog and KV snapshot.
			return429.Store(true)
			expireCache()
			svc.refreshAntigravityModels(t.Context())
			svc.WaitAntigravityProbes()

			if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
				t.Fatalf("transient 429 wiped published model catalog")
			}
			sel2 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
			if sel2.AICodeExperience != "exp-429-verified" || !sel2.AICodeJetskiEnabled || sel2.AICodeUserTier != "tier-v1" || !sel2.AICodeFlagsLoaded {
				t.Fatalf("transient 429 wiped KV/catalog metadata: %+v", sel2)
			}
			cachedAfter429 := svc.cachedAntigravityHints(auth)
			if cachedAfter429.strictAICodeDenial {
				t.Fatalf("transient 429 marked cached hints as strictAICodeDenial: %+v", cachedAfter429)
			}
			if _, ok := cachedAfter429.ModelIDs["gemini-3-flash"]; !ok {
				t.Fatalf("transient 429 cleared cached ModelIDs: %+v", cachedAfter429)
			}
			antigravityCapabilityMu.RLock()
			forbiddenFailure := antigravityAuthFailureCache[key]
			antigravityCapabilityMu.RUnlock()
			if forbiddenFailure.failures != 0 {
				t.Fatalf("transient 429 recorded route-level forbidden backoff: %+v", forbiddenFailure)
			}

			// Phase 3: Recovery after the transient 429 clears refreshes the catalog cleanly.
			return429.Store(false)
			tierVersion.Store(2)
			currentTime = currentTime.Add(2 * time.Hour)
			svc.refreshAntigravityModels(t.Context())
			svc.WaitAntigravityProbes()

			sel3 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
			if sel3.AICodeUserTier != "tier-v2" || !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
				t.Fatalf("catalog did not recover after 429 cleared: %+v", sel3)
			}
		})
	}
}

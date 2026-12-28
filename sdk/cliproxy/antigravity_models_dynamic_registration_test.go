package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/publication"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestAntigravityDeprecatedModelPublishedAndRoutedThroughPublicRegistry(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	const (
		deprecatedDynamicID = "gemini-deprecated-dynamic-38-flash"
		replacementDynamic  = "gemini-4-hydrogen-high"
		deprecatedStaticID  = "gemini-deprecated-static-legacy"
		replacementStatic   = "gemini-3-flash"
		orphanDeprecatedID  = "gemini-deprecated-orphan-target"
		cycleDeprecatedA    = "gemini-deprecated-cycle-a"
		cycleDeprecatedB    = "gemini-deprecated-cycle-b"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"models": {
				%q: {"model": "MODEL_PLACEHOLDER_M650"},
				%q: {"model": "MODEL_PLACEHOLDER_M18"}
			},
			"webSearchModelIds": [%q],
			"deprecatedModelIds": {
				%q: {"newModelId": %q, "newModelEnum": "MODEL_PLACEHOLDER_M650"},
				%q: {"newModelId": %q, "newModelEnum": "MODEL_PLACEHOLDER_M18"},
				%q: {"newModelId": "non-existent-replacement", "newModelEnum": "MODEL_MISSING"},
				%q: {"newModelId": %q},
				%q: {"newModelId": %q}
			}
		}`,
			replacementDynamic,
			replacementStatic,
			replacementDynamic,
			deprecatedDynamicID, replacementDynamic,
			deprecatedStaticID, replacementStatic,
			orphanDeprecatedID,
			cycleDeprecatedA, cycleDeprecatedB,
			cycleDeprecatedB, cycleDeprecatedA,
		)
	}))
	t.Cleanup(srv.Close)

	manager := coreauth.NewManager(nil, nil, nil)
	svc := &Service{cfg: &config.Config{}, coreManager: manager}
	cred := antigravityTestAuth("deprecated-public-entry", srv.URL)
	cred.Metadata["refresh_token"] = "refresh-deprecated-public"
	auth, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	svc.registerModelsForAuth(t.Context(), auth)
	svc.WaitAntigravityProbes()

	// Both deprecated aliases whose targets are advertised must be routable via public provider lookup.
	for _, depID := range []string{deprecatedDynamicID, deprecatedStaticID} {
		providers := util.GetProviderName(depID)
		if !slices.Contains(providers, "antigravity") {
			t.Fatalf("util.GetProviderName(%q) = %v, want antigravity", depID, providers)
		}
		if !GlobalModelRegistry().ClientSupportsModel(auth.ID, depID) {
			t.Fatalf("ClientSupportsModel(%q, %q) = false, want true", auth.ID, depID)
		}
	}

	// SelectAntigravityModel must reroute the deprecated alias to the replacement ID and enum.
	selDyn := coreauth.SelectAntigravityModel(t.Context(), auth, deprecatedDynamicID, "", nil)
	if selDyn.ID != replacementDynamic || selDyn.Enum != "MODEL_PLACEHOLDER_M650" {
		t.Fatalf("SelectAntigravityModel(%q) = %+v, want ID=%q Enum=MODEL_PLACEHOLDER_M650", deprecatedDynamicID, selDyn, replacementDynamic)
	}
	selStatic := coreauth.SelectAntigravityModel(t.Context(), auth, deprecatedStaticID, "", nil)
	if selStatic.ID != replacementStatic || selStatic.Enum != "MODEL_PLACEHOLDER_M18" {
		t.Fatalf("SelectAntigravityModel(%q) = %+v, want ID=%q Enum=MODEL_PLACEHOLDER_M18", deprecatedStaticID, selStatic, replacementStatic)
	}

	// Deprecated aliases pointing to unavailable targets or cycles must NOT be published.
	for _, invalidID := range []string{orphanDeprecatedID, cycleDeprecatedA, cycleDeprecatedB} {
		if GlobalModelRegistry().ClientSupportsModel(auth.ID, invalidID) {
			t.Fatalf("ClientSupportsModel(%q, %q) = true, want false for unavailable/cyclic target", auth.ID, invalidID)
		}
		if providers := util.GetProviderName(invalidID); slices.Contains(providers, "antigravity") {
			t.Fatalf("util.GetProviderName(%q) = %v, must not include antigravity", invalidID, providers)
		}
	}

	// Excluding the replacement model must also suppress publishing the deprecated alias.
	excludedAuth := auth.Clone()
	excludedAuth.Attributes = map[string]string{
		"base_url":        srv.URL,
		"excluded_models": replacementStatic,
	}
	hints := svc.cachedAntigravityHints(auth)
	filtered := svc.antigravityModelsForHintsWithConfig(excludedAuth, hints, &config.Config{})
	for _, m := range filtered {
		if m != nil && m.ID == deprecatedStaticID {
			t.Fatalf("deprecated alias %q was published even though target %q is excluded", deprecatedStaticID, replacementStatic)
		}
	}
}

func TestAntigravityDynamicOrchestratorDescriptionsRequireBusinessAndExactListing(t *testing.T) {
	hints, ok := sdkauth.ParseAntigravityModelCapabilityHints([]byte(`{"models":{"gemini-4-hydrogen-high":{},"gemini-pro-orchestrator":{"displayName":"Business model"},"new-model":{"maxTokens":4000},"hidden":{"isInternal":true},"disabled":{"disabled":true},"excluded":{}}}`))
	if !ok {
		t.Fatal("invalid fixture")
	}
	for _, business := range []bool{false, true} {
		models, _ := publication.BuildAntigravityCatalog(nil, hints, publication.AntigravityOptions{Excluded: []string{"excluded"}, Business: business})
		byID := make(map[string]*ModelInfo)
		for _, m := range models {
			byID[m.ID] = m
		}
		if _, listed := byID[sdkauth.AntigravityOrchestratorProModelID]; listed != business {
			t.Fatalf("business=%v: orchestrator listed=%v", business, listed)
		}
		for _, id := range []string{sdkauth.AntigravityOrchestratorWorkerModelID, "hidden", "disabled", "excluded"} {
			if byID[id] != nil {
				t.Fatalf("business=%v: unexpected model %q", business, id)
			}
		}
		if model := byID["new-model"]; model == nil || model.ContextLength != 4000 || model.MaxCompletionTokens != 0 {
			t.Fatalf("upstream limits not preserved: %+v", model)
		}
	}
}

func TestAntigravityModelProbeIntegratesV1AlphaControlPlaneAndPublishesKV(t *testing.T) {
	t.Run("v1internal_mode_makes_zero_v1alpha_calls", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var tokenHits, v1alphaHits, v1internalHits atomic.Int32
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenHits.Add(1)
			http.Error(w, "unexpected token call", http.StatusInternalServerError)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			v1alphaHits.Add(1)
			http.Error(w, "unexpected v1alpha call", http.StatusInternalServerError)
		}))
		t.Cleanup(aicodeSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			v1internalHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "v1internal"
		svc := &Service{cfg: cfg, coreManager: manager}
		cred := antigravityTestAuth("v1internal-only-mode", v1internalSrv.URL)
		cred.Metadata["refresh_token"] = "refresh-v1internal-only"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

		svc.registerModelsForAuth(t.Context(), auth)
		svc.WaitAntigravityProbes()

		if v1internalHits.Load() != 1 {
			t.Fatalf("v1internal hits = %d, want 1", v1internalHits.Load())
		}
		if tokenHits.Load() != 0 || v1alphaHits.Load() != 0 {
			t.Fatalf("v1internal mode made unexpected v1alpha calls: token=%d v1alpha=%d", tokenHits.Load(), v1alphaHits.Load())
		}
	})

	t.Run("auto_mode_gating_on_fetch_licenses_and_kv_publication", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "probe.db")); errConfigure != nil {
			t.Fatal(errConfigure)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Error(errShutdown)
			}
		})

		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		currentTime := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return currentTime }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var tokenHits, configHits, licenseHits atomic.Int32
		var fetchLicensesFlag atomic.Bool

		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenHits.Add(1)
			if errParse := r.ParseForm(); errParse != nil {
				t.Errorf("ParseForm() error = %v", errParse)
			}
			if got := r.FormValue("scope"); got != antigravity.AICodeScope {
				t.Errorf("token scope = %q, want %q", got, antigravity.AICodeScope)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"aicode-downscoped-tok-1","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Authorization"); got != "Bearer aicode-downscoped-tok-1" {
				t.Errorf("Authorization = %q, want Bearer aicode-downscoped-tok-1", got)
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case sdkauth.AntigravityAICodeFetchConfigPath:
				configHits.Add(1)
				_, _ = fmt.Fprintf(w, `{
					"experimentConfig": {
						"experimentFlags": [
							{"name": "use-aicode-jetski-endpoint", "boolValue": true},
							{"name": "use-aicode-fetch-licenses", "boolValue": %t}
						]
					},
					"availableExperiences": [
						{
							"name": "chat-gemini-3-flash",
							"model": {"modelId": "gemini-3-flash", "supportedFeatures": ["SEARCH_AS_A_TOOL"]},
							"surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}
						}
					],
					"agySurfaceConfig": {
						"agentExperiences": {"experienceNames": ["chat-gemini-3-flash"], "defaultExperience": "chat-gemini-3-flash"},
						"imageGenerationExperiences": {"experienceNames": ["img-exp-1"], "defaultExperience": "img-exp-1"}
					}
				}`, fetchLicensesFlag.Load())
			case sdkauth.AntigravityAICodeFetchLicensesPath:
				licenseHits.Add(1)
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier","tierDisplayName":"Google AI Pro"}]}`)
			default:
				http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "auto"
		svc := &Service{cfg: cfg, coreManager: manager}
		cred := antigravityTestAuth("auto-aicode-kv", v1internalSrv.URL)
		cred.Metadata["refresh_token"] = "refresh-auto-kv"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

		// 1. auto mode with use-aicode-fetch-licenses=false: must skip fetchLicenses.
		fetchLicensesFlag.Store(false)
		svc.registerModelsForAuth(t.Context(), auth)
		svc.WaitAntigravityProbes()

		if tokenHits.Load() != 1 || configHits.Load() != 1 || licenseHits.Load() != 0 {
			t.Fatalf("hits = token:%d config:%d licenses:%d, want 1/1/0", tokenHits.Load(), configHits.Load(), licenseHits.Load())
		}
		sel := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if sel.Enum != "MODEL_PLACEHOLDER_M18" || sel.AICodeExperience != "chat-gemini-3-flash" ||
			!sel.AICodeFlagsLoaded || !sel.AICodeJetskiEnabled || sel.AICodePreprodEnabled || sel.AICodeUserTier != "" ||
			sel.AICodeSurfaceConfig == nil || sel.AICodeSurfaceConfig.DefaultExperienceForRequestType("image_gen") != "img-exp-1" {
			t.Fatalf("auto(licenses=false) selection = %+v", sel)
		}

		// 2. auto mode with use-aicode-fetch-licenses=true: reuses cached token and fetches licenses.
		fetchLicensesFlag.Store(true)
		currentTime = currentTime.Add(10 * time.Minute)
		key := svc.antigravityCapabilityKey(auth)
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[key]
		entry.expiresAt = time.Time{}
		antigravityCapabilityCache[key] = entry
		antigravityCapabilityMu.Unlock()

		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()

		if tokenHits.Load() != 1 {
			t.Fatalf("tokenHits = %d, want 1 (cached downscoped token must be reused)", tokenHits.Load())
		}
		if configHits.Load() != 2 || licenseHits.Load() != 1 {
			t.Fatalf("hits = config:%d licenses:%d, want 2/1", configHits.Load(), licenseHits.Load())
		}
		sel2 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if sel2.AICodeUserTier != "g1-pro-tier" || !sel2.AICodeFlagsLoaded {
			t.Fatalf("auto(licenses=true) selection = %+v, want UserTier=g1-pro-tier", sel2)
		}
		snap, okSnap := manager.LookupAntigravityAICodeSnapshot(t.Context(), auth)
		if !okSnap || snap.UserTier != "g1-pro-tier" || !snap.FlagsLoaded {
			t.Fatalf("LookupAntigravityAICodeSnapshot = (%+v, %v)", snap, okSnap)
		}

		// 3. v1alpha mode (via USE_AICODE=true) must call fetchLicenses even when flag is false.
		fetchLicensesFlag.Store(false)
		t.Setenv("USE_AICODE", "true")
		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()

		if licenseHits.Load() != 2 {
			t.Fatalf("v1alpha mode licenseHits = %d, want 2 (always fetch licenses in v1alpha mode)", licenseHits.Load())
		}
	})

	t.Run("tos_violation_skips_v1alpha_when_skip_refresh_enabled", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var tokenHits, aicodeHits, legacyHits atomic.Int32
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenHits.Add(1)
			http.Error(w, "unexpected token call", http.StatusInternalServerError)
		}))
		t.Cleanup(tokenSrv.Close)
		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			aicodeHits.Add(1)
			http.Error(w, "unexpected aicode call", http.StatusInternalServerError)
		}))
		t.Cleanup(aicodeSrv.Close)
		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			legacyHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "v1alpha"
		cfg.Antigravity.SkipRefreshOnTOSViolation = true
		svc := &Service{cfg: cfg}
		cred := antigravityTestAuth("tos-skip-aicode", v1internalSrv.URL)
		cred.Status = coreauth.StatusError
		cred.LastError = &coreauth.Error{HTTPStatus: http.StatusForbidden, Code: "tos_violation", Message: "TOS_VIOLATION"}
		cred.Metadata["refresh_token"] = "refresh-tos-skip"

		_, hints := svc.fetchAntigravityModelCapabilityHints(t.Context(), cred)
		if hints.ModelIDs != nil || legacyHits.Load() != 0 {
			t.Fatalf("TOS-denied credential obtained a legacy catalog: calls=%d models=%v", legacyHits.Load(), hints.ModelIDs)
		}
		if tokenHits.Load() != 0 || aicodeHits.Load() != 0 {
			t.Fatalf("TOS_VIOLATION with skip-refresh-on-tos-violation made v1alpha calls: token=%d aicode=%d", tokenHits.Load(), aicodeHits.Load())
		}
		allowed := antigravityTestAuth("allowed-v1internal-catalog", v1internalSrv.URL)
		legacy := &Service{cfg: &config.Config{}}
		_, verified := legacy.fetchAntigravityModelCapabilityHints(t.Context(), allowed)
		if _, ok := verified.ModelIDs["gemini-3-flash"]; !ok || legacyHits.Load() != 1 {
			t.Fatalf("authorized legacy probe: calls=%d models=%v", legacyHits.Load(), verified.ModelIDs)
		}
	})
}

func TestAntigravityModelProbePreprodConsistencyAndScopeCooldown(t *testing.T) {
	t.Run("prod_preprod_refetch_and_contradictory_flag_protection", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "preprod.db")); errConfigure != nil {
			t.Fatal(errConfigure)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Error(errShutdown)
			}
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var prodConfigHits, prodLicenseHits, preprodConfigHits, preprodLicenseHits atomic.Int32
		var preprodFlagValue atomic.Bool
		preprodFlagValue.Store(true)

		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"aicode-preprod-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		prodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case sdkauth.AntigravityAICodeFetchConfigPath:
				prodConfigHits.Add(1)
				_, _ = fmt.Fprint(w, `{
					"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-from-prod"]}},
					"experimentConfig": {
						"experimentFlags": [
							{"name": "use-aicode-preprod-endpoint", "boolValue": true},
							{"name": "use-aicode-fetch-licenses", "boolValue": true}
						]
					},
					"availableExperiences": [
						{"name": "exp-from-prod", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}
					]
				}`)
			case sdkauth.AntigravityAICodeFetchLicensesPath:
				prodLicenseHits.Add(1)
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"prod-tier"}]}`)
			}
		}))
		t.Cleanup(prodSrv.Close)

		preprodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case sdkauth.AntigravityAICodeFetchConfigPath:
				preprodConfigHits.Add(1)
				expName := "exp-from-preprod"
				if !preprodFlagValue.Load() {
					expName = "exp-corrupt-contradictory"
				}
				_, _ = fmt.Fprintf(w, `{
					"agySurfaceConfig": {"agentExperiences": {"experienceNames": [%q]}},
					"experimentConfig": {
						"experimentFlags": [
							{"name": "use-aicode-preprod-endpoint", "boolValue": %t},
							{"name": "use-aicode-fetch-licenses", "boolValue": true}
						]
					},
					"availableExperiences": [
						{"name": %q, "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}
					]
				}`, expName, preprodFlagValue.Load(), expName)
			case sdkauth.AntigravityAICodeFetchLicensesPath:
				preprodLicenseHits.Add(1)
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"preprod-ultra-tier"}]}`)
			}
		}))
		t.Cleanup(preprodSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		origPreprodEP := antigravityAICodePreprodEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = prodSrv.URL
		antigravityAICodePreprodEndpoint = preprodSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
			antigravityAICodePreprodEndpoint = origPreprodEP
		})

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "auto"
		svc := &Service{cfg: cfg, coreManager: manager}
		cred := antigravityTestAuth("preprod-consistency", v1internalSrv.URL)
		cred.Metadata["refresh_token"] = "refresh-preprod"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

		// Phase 1: consistent prod(true) -> preprod(true) adopts preprod config and uses preprod for fetchLicenses.
		svc.registerModelsForAuth(t.Context(), auth)
		svc.WaitAntigravityProbes()

		if prodConfigHits.Load() != 1 || preprodConfigHits.Load() != 1 || prodLicenseHits.Load() != 0 || preprodLicenseHits.Load() != 1 {
			t.Fatalf("hits prodCfg=%d preprodCfg=%d prodLic=%d preprodLic=%d, want 1/1/0/1",
				prodConfigHits.Load(), preprodConfigHits.Load(), prodLicenseHits.Load(), preprodLicenseHits.Load())
		}
		sel := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if sel.AICodeExperience != "exp-from-preprod" || !sel.AICodePreprodEnabled || sel.AICodeUserTier != "preprod-ultra-tier" || !sel.AICodeFlagsLoaded {
			t.Fatalf("consistent preprod selection = %+v", sel)
		}

		// Phase 2: contradictory preprod(false) fails transiently without corrupting existing valid snapshot.
		preprodFlagValue.Store(false)
		key := svc.antigravityCapabilityKey(auth)
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[key]
		entry.expiresAt = time.Time{}
		antigravityCapabilityCache[key] = entry
		antigravityCapabilityMu.Unlock()

		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()

		if preprodConfigHits.Load() != 2 || preprodLicenseHits.Load() != 1 {
			t.Fatalf("contradictory refresh hits preprodCfg=%d preprodLic=%d, want 2/1", preprodConfigHits.Load(), preprodLicenseHits.Load())
		}
		selAfter := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if selAfter.AICodeExperience != "exp-from-preprod" || !selAfter.AICodePreprodEnabled || selAfter.AICodeUserTier != "preprod-ultra-tier" || !selAfter.AICodeFlagsLoaded {
			t.Fatalf("contradictory preprod response corrupted existing snapshot: %+v", selAfter)
		}

		// Phase 3: explicit AICODE_ENDPOINT_URL override must NOT auto-switch to preprod.
		t.Setenv("AICODE_ENDPOINT_URL", prodSrv.URL)
		preprodHitsBeforeExplicit := preprodConfigHits.Load()
		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()
		if preprodConfigHits.Load() != preprodHitsBeforeExplicit {
			t.Fatalf("explicit AICODE_ENDPOINT_URL unexpectedly probed preprod: got %d, want %d", preprodConfigHits.Load(), preprodHitsBeforeExplicit)
		}
		selExplicit := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if selExplicit.AICodeExperience != "exp-from-prod" || selExplicit.AICodeUserTier != "prod-tier" {
			t.Fatalf("explicit AICODE_ENDPOINT_URL selection = %+v, want exp-from-prod / prod-tier", selExplicit)
		}
	})

	t.Run("invalid_scope_sets_cooldown_without_authorizing_auto_catalog", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		currentTime := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return currentTime }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var tokenHits, v1internalHits atomic.Int32
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":"invalid_scope","error_description":"missing aicode scope"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			v1internalHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "auto"
		svc := &Service{cfg: cfg, coreManager: manager}
		cred := antigravityTestAuth("scope-cooldown", v1internalSrv.URL)
		cred.Metadata["refresh_token"] = "refresh-missing-scope"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

		// Auto must not publish a catalog after v1alpha explicitly rejects its scope.
		svc.registerModelsForAuth(t.Context(), auth)
		svc.WaitAntigravityProbes()

		if tokenHits.Load() != 1 || v1internalHits.Load() != 1 {
			t.Fatalf("1st probe hits token=%d v1internal=%d, want 1/1", tokenHits.Load(), v1internalHits.Load())
		}
		if GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
			t.Fatal("v1internal models were registered for the rejected auto route")
		}

		// 2nd probe after 30m (< 1h cooldown): must NOT retry /token.
		currentTime = currentTime.Add(30 * time.Minute)
		key := svc.antigravityCapabilityKey(auth)
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[key]
		entry.expiresAt = time.Time{}
		antigravityCapabilityCache[key] = entry
		antigravityCapabilityMu.Unlock()

		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()

		if tokenHits.Load() != 1 || v1internalHits.Load() != 2 {
			t.Fatalf("during cooldown hits token=%d v1internal=%d, want 1/2", tokenHits.Load(), v1internalHits.Load())
		}

		// 3rd probe after +31m (61m total > 1h cooldown): /token is retried.
		currentTime = currentTime.Add(31 * time.Minute)
		antigravityCapabilityMu.Lock()
		entry = antigravityCapabilityCache[key]
		entry.expiresAt = time.Time{}
		antigravityCapabilityCache[key] = entry
		antigravityCapabilityMu.Unlock()

		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()

		if tokenHits.Load() != 2 || v1internalHits.Load() != 3 {
			t.Fatalf("after cooldown expiry hits token=%d v1internal=%d, want 2/3", tokenHits.Load(), v1internalHits.Load())
		}
		allowed := antigravityTestAuth("allowed-scope-control", v1internalSrv.URL)
		legacy := &Service{cfg: &config.Config{}}
		_, verified := legacy.fetchAntigravityModelCapabilityHints(t.Context(), allowed)
		if _, ok := verified.ModelIDs["gemini-3-flash"]; !ok || v1internalHits.Load() != 4 || tokenHits.Load() != 2 {
			t.Fatalf("authorized legacy probe should not need AICode: models=%v", verified.ModelIDs)
		}
	})

	t.Run("fetchConfig_scope_insufficient_sets_cooldown", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		currentTime := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return currentTime }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var configHits atomic.Int32
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"aicode-tok-scope","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			configHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)
		}))
		t.Cleanup(aicodeSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "auto"
		svc := &Service{cfg: cfg, coreManager: manager}
		cred := antigravityTestAuth("fetchcfg-scope-cooldown", v1internalSrv.URL)
		cred.Metadata["refresh_token"] = "refresh-fetchcfg-scope"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

		svc.registerModelsForAuth(t.Context(), auth)
		svc.WaitAntigravityProbes()
		if configHits.Load() != 1 {
			t.Fatalf("configHits = %d, want 1", configHits.Load())
		}

		// Re-probe during 1h cooldown must skip fetchConfig completely.
		currentTime = currentTime.Add(30 * time.Minute)
		key := svc.antigravityCapabilityKey(auth)
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[key]
		entry.expiresAt = time.Time{}
		antigravityCapabilityCache[key] = entry
		antigravityCapabilityMu.Unlock()

		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()
		if configHits.Load() != 1 {
			t.Fatalf("configHits during cooldown = %d, want 1", configHits.Load())
		}
	})

	t.Run("v1internal_failure_and_v1alpha_authoritative_empty_clears_stale_models", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "empty.db")); errConfigure != nil {
			t.Fatal(errConfigure)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Error(errShutdown)
			}
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var failV1Internal, emptyV1Alpha atomic.Bool

		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"aicode-empty-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
				_, _ = fmt.Fprint(w, `{"licenses":[]}`)
				return
			}
			if emptyV1Alpha.Load() {
				_, _ = fmt.Fprint(w, `{
					"availableModels": [],
					"availableExperiences": [],
					"experimentConfig": {"experimentFlags": [{"name": "use-aicode-jetski-endpoint", "boolValue": true}]}
				}`)
				return
			}
			_, _ = fmt.Fprint(w, `{
				"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-flash-initial"]}},
				"availableExperiences": [
					{"name": "exp-flash-initial", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}
				],
				"experimentConfig": {"experimentFlags": [{"name": "use-aicode-jetski-endpoint", "boolValue": false}]}
			}`)
		}))
		t.Cleanup(aicodeSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if failV1Internal.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "v1alpha"
		svc := &Service{cfg: cfg, coreManager: manager}
		cred := antigravityTestAuth("v1alpha-auth-empty", v1internalSrv.URL)
		cred.Metadata["refresh_token"] = "refresh-auth-empty"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

		// Phase 1: initial catalog registers gemini-3-flash.
		svc.registerModelsForAuth(t.Context(), auth)
		svc.WaitAntigravityProbes()
		if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
			t.Fatal("expected gemini-3-flash to be registered initially")
		}
		selBefore := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if selBefore.Enum != "MODEL_PLACEHOLDER_M18" || selBefore.AICodeExperience != "exp-flash-initial" {
			t.Fatalf("initial selection = %+v", selBefore)
		}

		// Phase 2: v1internal fails (503) and v1alpha returns empty availableExperiences
		// without agySurfaceConfig -> fails Hub 2.36.0 catalog gates and preserves prior
		// healthy catalog instead of wiping models on corrupt/empty fetchConfig.
		failV1Internal.Store(true)
		emptyV1Alpha.Store(true)
		key := svc.antigravityCapabilityKey(auth)
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[key]
		entry.expiresAt = time.Time{}
		antigravityCapabilityCache[key] = entry
		antigravityCapabilityMu.Unlock()

		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()

		if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
			t.Fatal("gemini-3-flash was erroneously revoked by invalid empty fetchConfig failing catalog gates")
		}
		selAfter := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if selAfter.Enum != "MODEL_PLACEHOLDER_M18" || selAfter.AICodeExperience != "exp-flash-initial" {
			t.Fatalf("post-invalid-config selection = %+v, want preserved prior valid catalog", selAfter)
		}
	})
}

func TestAntigravityModelProbeExcludesCustomAICodeGatewayFromV1Internal(t *testing.T) {
	t.Run("custom_gateway_in_aicode_endpoint_and_base_urls_never_receives_full_scope_token", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")

		const (
			fullScopeToken  = "full-scope-oauth-access-token-secret"
			downscopedToken = "downscoped-aicode-only-token"
		)

		var gwAICodeHits, ccpaHits atomic.Int32
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`, downscopedToken)
		}))
		t.Cleanup(tokenSrv.Close)

		customGatewaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if gotAuth := r.Header.Get("Authorization"); gotAuth == "Bearer "+fullScopeToken {
				t.Errorf("custom AICode gateway leaked full-scope access_token on %s", r.URL.Path)
			}
			if r.URL.Path == sdkauth.AntigravityModelsPath {
				t.Errorf("custom AICode gateway unexpectedly received v1internal request %s", r.URL.Path)
				http.Error(w, "v1internal forbidden on custom aicode gateway", http.StatusForbidden)
				return
			}
			if gotAuth := r.Header.Get("Authorization"); gotAuth != "Bearer "+downscopedToken {
				t.Errorf("custom AICode gateway Authorization = %q, want Bearer %s", gotAuth, downscopedToken)
			}
			gwAICodeHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{
				"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-custom-gw"]}},
				"availableExperiences": [{"name": "exp-custom-gw", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}],
				"experimentConfig": {"experimentFlags": [{"name": "use-aicode-jetski-endpoint", "boolValue": true}]}
			}`)
		}))
		t.Cleanup(customGatewaySrv.Close)

		ccpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ccpaHits.Add(1)
			if gotAuth := r.Header.Get("Authorization"); gotAuth != "Bearer "+fullScopeToken {
				t.Errorf("CCPA Authorization = %q, want Bearer %s", gotAuth, fullScopeToken)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(ccpaSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", customGatewaySrv.URL)

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "auto"
		svc := &Service{cfg: cfg, coreManager: manager}
		cred := antigravityTestAuth("custom-gw-isolation", customGatewaySrv.URL)
		cred.Attributes = map[string]string{
			"base_urls": customGatewaySrv.URL + "," + ccpaSrv.URL,
		}
		cred.Metadata["access_token"] = fullScopeToken
		cred.Metadata["refresh_token"] = "refresh-custom-gw"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

		svc.registerModelsForAuth(t.Context(), auth)
		svc.WaitAntigravityProbes()

		if gwAICodeHits.Load() != 1 || ccpaHits.Load() != 1 {
			t.Fatalf("hits gwAICode=%d ccpa=%d, want 1/1", gwAICodeHits.Load(), ccpaHits.Load())
		}
		sel := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if sel.Enum != "MODEL_PLACEHOLDER_M18" || sel.AICodeExperience != "exp-custom-gw" || !sel.AICodeJetskiEnabled {
			t.Fatalf("selection = %+v", sel)
		}
	})

	t.Run("custom_gateway_only_in_base_urls_falls_back_to_ccpa_default", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")

		const (
			fullScopeToken  = "full-scope-fallback-secret"
			downscopedToken = "downscoped-fallback-tok"
		)

		var gwAICodeHits, ccpaFallbackHits atomic.Int32
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`, downscopedToken)
		}))
		t.Cleanup(tokenSrv.Close)

		customGatewaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if gotAuth := r.Header.Get("Authorization"); gotAuth == "Bearer "+fullScopeToken || r.URL.Path == sdkauth.AntigravityModelsPath {
				t.Errorf("custom gateway received forbidden v1internal/full-scope request: path=%s auth=%q", r.URL.Path, gotAuth)
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			gwAICodeHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-gw-only"]}},"availableExperiences":[{"name":"exp-gw-only","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}]}`)
		}))
		t.Cleanup(customGatewaySrv.Close)

		ccpaFallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ccpaFallbackHits.Add(1)
			if gotAuth := r.Header.Get("Authorization"); gotAuth != "Bearer "+fullScopeToken {
				t.Errorf("CCPA fallback Authorization = %q, want Bearer %s", gotAuth, fullScopeToken)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(ccpaFallbackSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origDefaultBase := antigravityModelDefaultBaseURL
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityModelDefaultBaseURL = ccpaFallbackSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityModelDefaultBaseURL = origDefaultBase
		})
		t.Setenv("AICODE_ENDPOINT_URL", customGatewaySrv.URL)

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "auto"
		svc := &Service{cfg: cfg, coreManager: manager}
		cred := antigravityTestAuth("custom-gw-only-fallback", customGatewaySrv.URL)
		cred.Attributes = map[string]string{"base_urls": customGatewaySrv.URL}
		cred.Metadata["access_token"] = fullScopeToken
		cred.Metadata["refresh_token"] = "refresh-gw-only"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

		svc.registerModelsForAuth(t.Context(), auth)
		svc.WaitAntigravityProbes()

		if gwAICodeHits.Load() != 1 || ccpaFallbackHits.Load() != 1 {
			t.Fatalf("hits gw=%d ccpaFallback=%d, want 1/1", gwAICodeHits.Load(), ccpaFallbackHits.Load())
		}
	})

	t.Run("filter_helper_handles_custom_hostnames_trailing_dot_and_ccpa_default", func(t *testing.T) {
		got := filterNonAICodeProbeBaseURLs(
			[]string{"https://CUSTOM-AICODE-GW.INTERNAL.", "https://custom-aicode-gw.internal:8443", "https://ccpa.example.com/"},
			"https://custom-aicode-gw.internal",
		)
		if !slices.Equal(got, []string{"https://ccpa.example.com"}) {
			t.Fatalf("filterNonAICodeProbeBaseURLs() = %v, want [https://ccpa.example.com]", got)
		}
		fallback := filterNonAICodeProbeBaseURLs(
			[]string{"https://custom-aicode-gw.internal:8443"},
			"https://CUSTOM-AICODE-GW.INTERNAL.",
		)
		if !slices.Equal(fallback, []string{antigravityModelBaseURLDaily}) {
			t.Fatalf("filterNonAICodeProbeBaseURLs(fallback) = %v, want [%s]", fallback, antigravityModelBaseURLDaily)
		}
	})
}

func TestAntigravityPersistedHintsScopeValidatedByRefreshGrant(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	baseTime := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	origNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return baseTime }
	t.Cleanup(func() { antigravityNowFunc = origNow })

	var failNewAccount atomic.Bool
	var v1internalHits, configHits atomic.Int32

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		rt := r.FormValue("refresh_token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"tok-for-%s","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`, rt)
	}))
	t.Cleanup(tokenSrv.Close)

	aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNewAccount.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
			if r.Header.Get("Authorization") == "Bearer tok-for-refresh-account-A" {
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-ultra-tier"}]}`)
			} else {
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"free-tier"}]}`)
			}
			return
		}
		configHits.Add(1)
		if r.Header.Get("Authorization") == "Bearer tok-for-refresh-account-A" {
			_, _ = fmt.Fprint(w, `{
				"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-account-A"]}},
				"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]},
				"availableExperiences":[{"name":"exp-account-A","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}]
			}`)
			return
		}
		_, _ = fmt.Fprint(w, `{
			"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-account-B"]}},
			"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":false}]},
			"availableExperiences":[{"name":"exp-account-B","model":{"modelId":"gemini-3.1-flash-lite"},"surfaceConfig":{"clientModelEnumName":"MODEL_GEMINI_3_1_FLASH_LITE"}}]
		}`)
	}))
	t.Cleanup(aicodeSrv.Close)

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failNewAccount.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		v1internalHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") == "Bearer token-account-A" {
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}},"deprecatedModelIds":{"gemini-legacy-acct-a":{"newModelId":"gemini-3-flash"}}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3.1-flash-lite":{"model":"MODEL_PLACEHOLDER_M99"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	origProdEP := antigravityAICodeProdEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	antigravityAICodeProdEndpoint = aicodeSrv.URL
	t.Cleanup(func() {
		antigravityAICodeTokenEndpoint = origTokenEP
		antigravityAICodeProdEndpoint = origProdEP
	})

	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = "v1alpha"
	svc := &Service{cfg: cfg, coreManager: manager}

	// Phase 1: Account A probes and persists hints with its grant_fingerprint.
	credA := antigravityTestAuth("shared-auth-switch", v1internalSrv.URL)
	credA.Metadata["access_token"] = "token-account-A"
	credA.Metadata["refresh_token"] = "refresh-account-A"
	credA.Metadata["project_id"] = "shared-project"
	authA, errReg := manager.Register(t.Context(), credA)
	if errReg != nil {
		t.Fatalf("Register(A) error = %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(authA.ID) })

	svc.registerModelsForAuth(t.Context(), authA)
	svc.WaitAntigravityProbes()

	persistedAuthA, existsA := manager.GetByID(authA.ID)
	if !existsA || persistedAuthA == nil {
		t.Fatal("authA missing after persistence")
	}
	rawHintsA, hasHintsA := persistedAuthA.Metadata[antigravityPersistedHintsMetaKey].(map[string]any)
	if !hasHintsA || rawHintsA == nil {
		t.Fatal("Account A did not persist antigravity_capability_hints")
	}
	grantFPA, _ := rawHintsA["grant_fingerprint"].(string)
	if grantFPA == "" || strings.Contains(grantFPA, "refresh-account-A") {
		t.Fatalf("Account A persisted invalid grant_fingerprint = %q", grantFPA)
	}

	// Phase 2: Same-account reload with matching refresh_token still hits persisted cache with 0 network probes.
	resetAntigravityCapabilityCache()
	hitsBeforeReload := v1internalHits.Load()
	cfgHitsBeforeReload := configHits.Load()
	cachedSame := svc.cachedAntigravityHints(persistedAuthA)
	if _, ok := cachedSame.ModelIDs["gemini-3-flash"]; !ok || cachedSame.aicodeUserTier != "g1-ultra-tier" || !cachedSame.aicodeExperimentFlags[coreauth.AntigravityAICodeFlagUseJetskiEndpoint] {
		t.Fatalf("same-account reload lost persisted hints: %+v", cachedSame)
	}
	svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), persistedAuthA)
	if v1internalHits.Load() != hitsBeforeReload || configHits.Load() != cfgHitsBeforeReload {
		t.Fatalf("same-account reload unexpectedly probed upstream: v1internal=%d->%d cfg=%d->%d",
			hitsBeforeReload, v1internalHits.Load(), cfgHitsBeforeReload, configHits.Load())
	}

	// Phase 3: Same auth ID switches to Account B's refresh_token while carrying Account A's old
	// antigravity_capability_hints in metadata -> Account B must NOT inherit Account A's models, tier, or flags.
	resetAntigravityCapabilityCache()
	failNewAccount.Store(true)

	acctBWithOldHints := persistedAuthA.Clone()
	acctBWithOldHints.Metadata["access_token"] = "token-account-B"
	acctBWithOldHints.Metadata["refresh_token"] = "refresh-account-B"
	acctBWithOldHints.Metadata[antigravityPersistedHintsMetaKey] = rawHintsA

	// Manager.Update must NOT copy Account A's persisted hints onto Account B when refresh_token changes.
	cleanAcctB := persistedAuthA.Clone()
	cleanAcctB.Metadata["access_token"] = "token-account-B"
	cleanAcctB.Metadata["refresh_token"] = "refresh-account-B"
	delete(cleanAcctB.Metadata, antigravityPersistedHintsMetaKey)
	updatedB, errUpdate := manager.Update(t.Context(), cleanAcctB)
	if errUpdate != nil {
		t.Fatalf("Update(B) error = %v", errUpdate)
	}
	if _, leaked := updatedB.Metadata[antigravityPersistedHintsMetaKey]; leaked {
		t.Fatal("Manager.Update copied Account A's antigravity_capability_hints onto Account B after refresh_token change")
	}

	// Even when stale Account A hints ARE directly present in Account B's metadata,
	// persistedAntigravityHintsForAuth and SelectAntigravityModel must discard them completely.
	acctBWithOldHints.RegistrationEpoch = updatedB.RegistrationEpoch
	cachedB := svc.cachedAntigravityHints(acctBWithOldHints)
	if cachedB.ModelIDs != nil || cachedB.aicodeUserTier != "" || cachedB.aicodeFlagsLoaded || len(cachedB.aicodeExperimentFlags) != 0 {
		t.Fatalf("Account B inherited Account A persisted hints: %+v", cachedB)
	}
	fetchedB := svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), acctBWithOldHints)
	if fetchedB.ModelIDs != nil || fetchedB.aicodeUserTier != "" || fetchedB.aicodeFlagsLoaded || len(fetchedB.aicodeExperimentFlags) != 0 {
		t.Fatalf("Account B inherited Account A hints on failed probe: %+v", fetchedB)
	}
	// Deprecated reroute fallback must also ignore mismatched grant_fingerprint.
	coldAcctB := &coreauth.Auth{
		ID:       "cold-acct-b-reroute",
		Provider: "antigravity",
		Metadata: map[string]any{
			"refresh_token":                  "refresh-account-B",
			antigravityPersistedHintsMetaKey: rawHintsA,
		},
	}
	selColdB := coreauth.SelectAntigravityModel(t.Context(), coldAcctB, "gemini-legacy-acct-a", "", nil)
	if selColdB.ID != "gemini-legacy-acct-a" {
		t.Fatalf("Account B inherited Account A persisted deprecated reroute: %+v", selColdB)
	}

	// Unstamped legacy hints (lacking grant_fingerprint) must also be discarded when a refresh grant is present.
	legacyHints := make(map[string]any, len(rawHintsA))
	for k, v := range rawHintsA {
		if k != "grant_fingerprint" {
			legacyHints[k] = v
		}
	}
	acctBWithLegacyHints := updatedB.Clone()
	acctBWithLegacyHints.Metadata[antigravityPersistedHintsMetaKey] = legacyHints
	if cachedLegacy := svc.cachedAntigravityHints(acctBWithLegacyHints); cachedLegacy.ModelIDs != nil || cachedLegacy.aicodeUserTier != "" || cachedLegacy.aicodeFlagsLoaded {
		t.Fatalf("Account B inherited unstamped legacy hints: %+v", cachedLegacy)
	}
}

func TestAntigravityAICodeScopeCooldownAndKVUnavailableDoNotResurrectMetadata(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	kvPath := filepath.Join(t.TempDir(), "cooldown-preserve.db")
	if errConfigure := kvstore.ConfigureLocal(true, kvPath); errConfigure != nil {
		t.Fatal(errConfigure)
	}
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Error(errShutdown)
		}
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	currentTime := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	origNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return currentTime }
	t.Cleanup(func() { antigravityNowFunc = origNow })

	var preprodScopeErr atomic.Bool
	var prodHits, preprodHits, v1internalHits atomic.Int32

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"aicode-preprod-preserve-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)

	prodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prodHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{
			"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-prod"]}},
			"experimentConfig": {"experimentFlags": [
				{"name": "use-aicode-preprod-endpoint", "boolValue": true},
				{"name": "use-aicode-fetch-licenses", "boolValue": true}
			]},
			"availableExperiences": [{"name": "exp-prod", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
		}`)
	}))
	t.Cleanup(prodSrv.Close)

	preprodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"preprod-verified-tier"}]}`)
			return
		}
		preprodHits.Add(1)
		if preprodScopeErr.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{
			"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-preprod-verified"]}},
			"experimentConfig": {"experimentFlags": [
				{"name": "use-aicode-preprod-endpoint", "boolValue": true},
				{"name": "use-aicode-jetski-endpoint", "boolValue": true},
				{"name": "use-aicode-fetch-licenses", "boolValue": true}
			]},
			"availableExperiences": [{"name": "exp-preprod-verified", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
		}`)
	}))
	t.Cleanup(preprodSrv.Close)

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v1internalHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	origProdEP := antigravityAICodeProdEndpoint
	origPreprodEP := antigravityAICodePreprodEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	antigravityAICodeProdEndpoint = prodSrv.URL
	antigravityAICodePreprodEndpoint = preprodSrv.URL
	t.Cleanup(func() {
		antigravityAICodeTokenEndpoint = origTokenEP
		antigravityAICodeProdEndpoint = origProdEP
		antigravityAICodePreprodEndpoint = origPreprodEP
	})

	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = "auto"
	svc := &Service{cfg: cfg, coreManager: manager}
	cred := antigravityTestAuth("cooldown-preserve-auth", v1internalSrv.URL)
	cred.Metadata["refresh_token"] = "refresh-cooldown-preserve"
	auth, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	// Phase 1: Establish verified preprod metadata.
	svc.registerModelsForAuth(t.Context(), auth)
	svc.WaitAntigravityProbes()
	sel1 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
	if sel1.AICodeExperience != "exp-preprod-verified" || !sel1.AICodePreprodEnabled || !sel1.AICodeJetskiEnabled || sel1.AICodeUserTier != "preprod-verified-tier" || !sel1.AICodeFlagsLoaded {
		t.Fatalf("Phase 1 selection = %+v", sel1)
	}

	expireCache := func() {
		key := svc.antigravityCapabilityKey(auth)
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[key]
		entry.expiresAt = time.Time{}
		antigravityCapabilityCache[key] = entry
		antigravityCapabilityMu.Unlock()
	}

	assertRevoked := func(phase string) {
		t.Helper()
		got := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if got.AICodeExperience != "" || got.AICodePreprodEnabled || got.AICodeJetskiEnabled || got.AICodeUserTier != "" || got.AICodeFlagsLoaded ||
			GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
			t.Fatalf("%s restored an unauthorized catalog: %+v", phase, got)
		}
	}
	// Phase 2: An explicit scope denial revokes the cached catalog.
	preprodScopeErr.Store(true)
	expireCache()
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()

	if preprodHits.Load() != 2 {
		t.Fatalf("Phase 2 preprodHits = %d, want 2", preprodHits.Load())
	}
	assertRevoked("scope denial")

	// Phase 3: The cooldown suppresses AICode probes and cannot restore its catalog.
	currentTime = currentTime.Add(30 * time.Minute)
	prodBeforeCooldown := prodHits.Load()
	preprodBeforeCooldown := preprodHits.Load()
	expireCache()
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()

	if prodHits.Load() != prodBeforeCooldown || preprodHits.Load() != preprodBeforeCooldown {
		t.Fatalf("Phase 3 unexpectedly probed during cooldown: prod=%d->%d preprod=%d->%d",
			prodBeforeCooldown, prodHits.Load(), preprodBeforeCooldown, preprodHits.Load())
	}
	assertRevoked("scope cooldown")

	// Phase 4: A KV outage cannot restore the revoked cached catalog.
	client, active, errClient := kvstore.CurrentKVClient()
	if errClient != nil || !active {
		t.Fatalf("CurrentKVClient() active=%v err=%v", active, errClient)
	}
	if errClose := client.(*kvstore.BoltStore).Close(); errClose != nil {
		t.Fatal(errClose)
	}

	expireCache()
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()

	cachedDuringKVOutage := svc.cachedAntigravityHints(auth)
	if !cachedDuringKVOutage.strictAICodeDenial || cachedDuringKVOutage.ModelIDs != nil || cachedDuringKVOutage.hasAICodeMetadata() {
		t.Fatalf("KV outage restored invalidated hints: %+v", cachedDuringKVOutage)
	}

	// Restored KV must not resurrect a previous publication.
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	if errConfigure := kvstore.ConfigureLocal(true, kvPath); errConfigure != nil {
		t.Fatal(errConfigure)
	}
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()

	assertRevoked("KV recovery")
}

func TestAntigravityRouteFingerprintRepublishesAcrossModeSwitchesWithinTTL(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "mode-switch.db")); errConfigure != nil {
		t.Fatal(errConfigure)
	}
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Error(errShutdown)
		}
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	currentTime := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	origNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return currentTime }
	t.Cleanup(func() { antigravityNowFunc = origNow })

	var configHits, licenseHits atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"aicode-mode-switch-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)

	aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
			licenseHits.Add(1)
			_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
			return
		}
		configHits.Add(1)
		_, _ = fmt.Fprint(w, `{
			"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-v1alpha-active"]}},
			"experimentConfig": {"experimentFlags": [{"name": "use-aicode-jetski-endpoint", "boolValue": true}]},
			"availableExperiences": [{"name": "exp-v1alpha-active", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
		}`)
	}))
	t.Cleanup(aicodeSrv.Close)

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	origProdEP := antigravityAICodeProdEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	antigravityAICodeProdEndpoint = aicodeSrv.URL
	t.Cleanup(func() {
		antigravityAICodeTokenEndpoint = origTokenEP
		antigravityAICodeProdEndpoint = origProdEP
	})

	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = "v1alpha"
	svc := &Service{cfg: cfg, coreManager: manager}
	cred := antigravityTestAuth("mode-switch-ttl", v1internalSrv.URL)
	cred.Metadata["refresh_token"] = "refresh-mode-switch"
	auth, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	// 1. Initial v1alpha probe publishes full AICode metadata.
	svc.registerModelsForAuth(t.Context(), auth)
	svc.WaitAntigravityProbes()
	selV1Alpha1 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
	if selV1Alpha1.AICodeExperience != "exp-v1alpha-active" || !selV1Alpha1.AICodeJetskiEnabled || selV1Alpha1.AICodeUserTier != "g1-pro-tier" || !selV1Alpha1.AICodeFlagsLoaded {
		t.Fatalf("Step 1 (v1alpha) selection = %+v", selV1Alpha1)
	}
	if configHits.Load() != 1 || licenseHits.Load() != 1 {
		t.Fatalf("Step 1 hits cfg=%d lic=%d, want 1/1", configHits.Load(), licenseHits.Load())
	}

	// 2. Switch to v1internal within TTL -> snapshot clears AICode metadata with 0 v1alpha calls.
	currentTime = currentTime.Add(2 * time.Minute)
	svc.cfgMu.Lock()
	svc.cfg.Antigravity.AICodeEndpointMode = "v1internal"
	svc.cfgMu.Unlock()
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()

	selV1Internal := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
	if selV1Internal.Enum != "MODEL_PLACEHOLDER_M18" || selV1Internal.AICodeExperience != "" || selV1Internal.AICodeJetskiEnabled || selV1Internal.AICodeUserTier != "" || selV1Internal.AICodeFlagsLoaded {
		t.Fatalf("Step 2 (v1internal) selection retained stale AICode metadata: %+v", selV1Internal)
	}
	if configHits.Load() != 1 || licenseHits.Load() != 1 {
		t.Fatalf("Step 2 (v1internal) unexpectedly hit v1alpha: cfg=%d lic=%d", configHits.Load(), licenseHits.Load())
	}

	// 3. Switch back to v1alpha STILL within TTL -> MUST republish v1alpha snapshot immediately
	// without waiting for TTL expiry and without redundant v1alpha network calls.
	currentTime = currentTime.Add(2 * time.Minute)
	svc.cfgMu.Lock()
	svc.cfg.Antigravity.AICodeEndpointMode = "v1alpha"
	svc.cfgMu.Unlock()
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()

	selV1Alpha2 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
	if selV1Alpha2.Enum != "MODEL_PLACEHOLDER_M18" || selV1Alpha2.AICodeExperience != "exp-v1alpha-active" || !selV1Alpha2.AICodeJetskiEnabled || selV1Alpha2.AICodeUserTier != "g1-pro-tier" || !selV1Alpha2.AICodeFlagsLoaded {
		t.Fatalf("Step 3 (back to v1alpha within TTL) stuck on stale v1internal snapshot: %+v", selV1Alpha2)
	}
	if configHits.Load() != 1 || licenseHits.Load() != 1 {
		t.Fatalf("Step 3 (back to v1alpha within TTL) unexpectedly re-probed upstream: cfg=%d lic=%d, want 1/1", configHits.Load(), licenseHits.Load())
	}
}

func TestAntigravityRouteFingerprintPreventsStaleCarryoverOnEndpointOrQuotaProjectChange(t *testing.T) {
	t.Run("switch_aicode_endpoint_transient_failure_does_not_carry_old_flags", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "ep-switch.db")); errConfigure != nil {
			t.Fatal(errConfigure)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Error(errShutdown)
			}
		})
		t.Setenv("USE_AICODE", "")

		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"aicode-ep-switch-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		epASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"endpoint-a-tier"}]}`)
				return
			}
			_, _ = fmt.Fprint(w, `{
				"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-endpoint-a"]}},
				"experimentConfig": {"experimentFlags": [{"name": "use-aicode-jetski-endpoint", "boolValue": true}]},
				"availableExperiences": [{"name": "exp-endpoint-a", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
			}`)
		}))
		t.Cleanup(epASrv.Close)

		epBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(epBSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "v1alpha"
		svc := &Service{cfg: cfg, coreManager: manager}
		cred := antigravityTestAuth("ep-switch-carryover", v1internalSrv.URL)
		cred.Metadata["refresh_token"] = "refresh-ep-switch"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

		// Phase 1: Endpoint A succeeds.
		t.Setenv("AICODE_ENDPOINT_URL", epASrv.URL)
		svc.registerModelsForAuth(t.Context(), auth)
		svc.WaitAntigravityProbes()
		selA := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if selA.AICodeExperience != "exp-endpoint-a" || !selA.AICodeJetskiEnabled || selA.AICodeUserTier != "endpoint-a-tier" {
			t.Fatalf("Endpoint A selection = %+v", selA)
		}

		// Phase 2: Switch to Endpoint B which fails transiently (503) while v1internal succeeds.
		// Must NOT carry Endpoint A's flags/experience/tier onto Endpoint B.
		t.Setenv("AICODE_ENDPOINT_URL", epBSrv.URL)
		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()
		selB := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if selB.AICodeExperience != "" || selB.AICodeJetskiEnabled || selB.AICodeUserTier != "" || selB.AICodeFlagsLoaded {
			t.Fatalf("Endpoint B transient failure leaked Endpoint A metadata: %+v", selB)
		}
	})

	t.Run("switch_quota_project_transient_failure_does_not_carry_old_flags", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "qp-switch.db")); errConfigure != nil {
			t.Fatal(errConfigure)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Error(errShutdown)
			}
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"aicode-qp-switch-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Goog-User-Project") == "qp-beta" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"qp-alpha-tier"}]}`)
				return
			}
			_, _ = fmt.Fprint(w, `{
				"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-qp-alpha"]}},
				"experimentConfig": {"experimentFlags": [{"name": "use-aicode-jetski-endpoint", "boolValue": true}]},
				"availableExperiences": [{"name": "exp-qp-alpha", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
			}`)
		}))
		t.Cleanup(aicodeSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "v1alpha"
		svc := &Service{cfg: cfg, coreManager: manager}
		cred := antigravityTestAuth("qp-switch-carryover", v1internalSrv.URL)
		cred.Attributes["quota_project"] = "qp-alpha"
		cred.Metadata["refresh_token"] = "refresh-qp-switch"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

		// Phase 1: quota_project=qp-alpha succeeds.
		svc.registerModelsForAuth(t.Context(), auth)
		svc.WaitAntigravityProbes()
		selAlpha := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if selAlpha.AICodeExperience != "exp-qp-alpha" || !selAlpha.AICodeJetskiEnabled || selAlpha.AICodeUserTier != "qp-alpha-tier" {
			t.Fatalf("qp-alpha selection = %+v", selAlpha)
		}

		// Phase 2: Switch quota_project=qp-beta -> transient 503 must NOT carry qp-alpha's flags.
		updated := auth.Clone()
		updated.Attributes["quota_project"] = "qp-beta"
		updated, errUpdate := manager.Update(t.Context(), updated)
		if errUpdate != nil {
			t.Fatalf("Update() error = %v", errUpdate)
		}
		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()
		selBeta := coreauth.SelectAntigravityModel(t.Context(), updated, "gemini-3-flash", "", nil)
		if selBeta.AICodeExperience != "" || selBeta.AICodeJetskiEnabled || selBeta.AICodeUserTier != "" || selBeta.AICodeFlagsLoaded {
			t.Fatalf("qp-beta transient failure leaked qp-alpha metadata: %+v", selBeta)
		}
	})
}

func TestAntigravityAICodeFetchLicensesTransientFailureVsEmptyList(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "licenses-tier.db")); errConfigure != nil {
		t.Fatal(errConfigure)
	}
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Error(errShutdown)
		}
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	// 0 = 200 pro-tier, 1 = 503 transient failure, 2 = 200 empty licenses: []
	var licenseMode atomic.Int32
	var expVersion atomic.Int32
	expVersion.Store(1)

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"aicode-lic-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)

	aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
			switch licenseMode.Load() {
			case 0:
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 2:
				_, _ = fmt.Fprint(w, `{"licenses":[]}`)
			}
			return
		}
		v := expVersion.Load()
		_, _ = fmt.Fprintf(w, `{
			"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-v%d"]}},
			"experimentConfig": {"experimentFlags": [{"name": "use-aicode-fetch-licenses", "boolValue": true}]},
			"availableExperiences": [{"name": "exp-v%d", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
		}`, v, v)
	}))
	t.Cleanup(aicodeSrv.Close)

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	origProdEP := antigravityAICodeProdEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	antigravityAICodeProdEndpoint = aicodeSrv.URL
	t.Cleanup(func() {
		antigravityAICodeTokenEndpoint = origTokenEP
		antigravityAICodeProdEndpoint = origProdEP
	})

	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = "v1alpha"
	svc := &Service{cfg: cfg, coreManager: manager}
	cred := antigravityTestAuth("licenses-tier-behavior", v1internalSrv.URL)
	cred.Metadata["refresh_token"] = "refresh-lic-tier"
	auth, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	expireCache := func() {
		key := svc.antigravityCapabilityKey(auth)
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[key]
		entry.expiresAt = time.Time{}
		antigravityCapabilityCache[key] = entry
		antigravityCapabilityMu.Unlock()
	}

	// Phase 1: fetchConfig 200 + fetchLicenses 200 -> sets g1-pro-tier.
	svc.registerModelsForAuth(t.Context(), auth)
	svc.WaitAntigravityProbes()
	sel1 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
	if sel1.AICodeUserTier != "g1-pro-tier" || sel1.AICodeExperience != "exp-v1" {
		t.Fatalf("Phase 1 selection = %+v", sel1)
	}

	// Phase 2: fetchConfig 200 (exp-v2) + fetchLicenses 503 -> adopts fresh config AND preserves g1-pro-tier.
	licenseMode.Store(1)
	expVersion.Store(2)
	expireCache()
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	sel2 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
	if sel2.AICodeExperience != "exp-v2" || sel2.AICodeUserTier != "g1-pro-tier" {
		t.Fatalf("Phase 2 (fetchLicenses 503) selection = %+v, want exp-v2 and preserved g1-pro-tier", sel2)
	}

	// Phase 3: fetchConfig 200 (exp-v3) + fetchLicenses 200 with empty licenses: []
	// Per Hub 2.36.0, fetchLicenses rejects responses missing userTier as a
	// validation error, so the prior verified userTier is preserved while adopting exp-v3.
	licenseMode.Store(2)
	expVersion.Store(3)
	expireCache()
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	sel3 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
	if sel3.AICodeExperience != "exp-v3" || sel3.AICodeUserTier != "g1-pro-tier" {
		t.Fatalf("Phase 3 (empty licenses: [] rejected as missing userTier) selection = %+v, want exp-v3 and preserved g1-pro-tier", sel3)
	}
}

func TestAntigravityV1AlphaAllDisabledAndLegacyWebSearchOnlyV1Internal(t *testing.T) {
	t.Run("v1internal_failure_and_v1alpha_all_disabled_revokes_stale_models", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var failV1Internal, allDisabledV1Alpha atomic.Bool
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"aicode-all-disabled-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
				_, _ = fmt.Fprint(w, `{"licenses":[]}`)
				return
			}
			if allDisabledV1Alpha.Load() {
				_, _ = fmt.Fprint(w, `{
					"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-disabled", "exp-replacement"]}},
					"availableExperiences": [
						{"name": "exp-disabled", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18", "disabled": true}},
						{"name": "exp-replacement", "model": {"modelId": "gemini-3.1-flash-lite"}, "surfaceConfig": {"clientModelEnumName": "MODEL_GEMINI_3_1_FLASH_LITE"}}
					],
					"availableModels": [
						{"modelId": "gemini-3-flash", "disabled": true}
					],
					"experimentConfig": {"experimentFlags": [{"name": "use-aicode-jetski-endpoint", "boolValue": true}]}
				}`)
				return
			}
			_, _ = fmt.Fprint(w, `{
				"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-enabled"]}},
				"availableExperiences": [
					{"name": "exp-enabled", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}
				]
			}`)
		}))
		t.Cleanup(aicodeSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if failV1Internal.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "v1alpha"
		svc := &Service{cfg: cfg, coreManager: manager}
		cred := antigravityTestAuth("v1alpha-all-disabled-revoke", v1internalSrv.URL)
		cred.Metadata["refresh_token"] = "refresh-all-disabled"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

		// Phase 1: Register gemini-3-flash.
		svc.registerModelsForAuth(t.Context(), auth)
		svc.WaitAntigravityProbes()
		if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
			t.Fatal("expected gemini-3-flash registered initially")
		}

		// Phase 2: v1internal fails (503) + v1alpha returns ONLY disabled items -> stale model revoked.
		failV1Internal.Store(true)
		allDisabledV1Alpha.Store(true)
		key := svc.antigravityCapabilityKey(auth)
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[key]
		entry.expiresAt = time.Time{}
		antigravityCapabilityCache[key] = entry
		antigravityCapabilityMu.Unlock()

		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()

		if GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
			t.Fatal("stale gemini-3-flash was NOT revoked when v1internal failed and all v1alpha items were disabled")
		}
		sel := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if sel.Enum != "" || sel.AICodeExperience != "" || !sel.AICodeFlagsLoaded || !sel.AICodeJetskiEnabled {
			t.Fatalf("post all-disabled selection = %+v", sel)
		}
	})

	t.Run("flags_select_verified_v1alpha_and_all_disabled_revokes_without_legacy_models", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		var v1alphaAllDisabled atomic.Bool
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"aicode-legacy-ws-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
				_, _ = fmt.Fprint(w, `{"licenses":[]}`)
				return
			}
			if v1alphaAllDisabled.Load() {
				_, _ = fmt.Fprint(w, `{
					"experimentConfig": {"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]},
				"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-disabled", "exp-lite"]}},
					"availableExperiences": [
						{"name": "exp-disabled", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18", "disabled": true}},
						{"name": "exp-lite", "model": {"modelId": "gemini-3.1-flash-lite"}, "surfaceConfig": {"clientModelEnumName": "MODEL_GEMINI_3_1_FLASH_LITE", "disabled": true}}
					]
				}`)
				return
			}
			_, _ = fmt.Fprint(w, `{
				"experimentConfig": {"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]},
				"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-legacy-merge"]}},
				"availableExperiences": [
					{
						"name": "exp-legacy-merge",
						"model": {"modelId": "gemini-3-flash"},
						"surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}
					}
				]
			}`)
		}))
		t.Cleanup(aicodeSrv.Close)

		// Legacy v1internal response with ONLY webSearchModelIds (no "models" key).
		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"webSearchModelIds":["gemini-3-flash"]}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "auto"
		svc := &Service{cfg: cfg, coreManager: manager}
		cred := antigravityTestAuth("legacy-ws-only-merge", v1internalSrv.URL)
		cred.Metadata["refresh_token"] = "refresh-legacy-ws"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

		// Phase 1: The server-selected v1alpha route may publish its own verified model and capabilities.
		svc.registerModelsForAuth(t.Context(), auth)
		svc.WaitAntigravityProbes()

		if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
			t.Fatal("expected gemini-3-flash registered from v1alpha under legacy webSearchModelIds-only v1internal")
		}
		if _, inherited := svc.cachedAntigravityHints(auth).WebSearchModelIDs["gemini-3-flash"]; inherited {
			t.Fatal("v1alpha catalog inherited an unverified capability from v1internal")
		}
		sel1 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if sel1.Enum != "MODEL_PLACEHOLDER_M18" || sel1.AICodeExperience != "exp-legacy-merge" || !sel1.AICodeFlagsLoaded {
			t.Fatalf("legacy merge selection = %+v", sel1)
		}

		// Phase 2: Legacy webSearchModelIds-only v1internal + v1alpha all-disabled -> revokes stale gemini-3-flash
		// because v1internal did NOT return an authoritative model catalog.
		v1alphaAllDisabled.Store(true)
		key := svc.antigravityCapabilityKey(auth)
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[key]
		entry.expiresAt = time.Time{}
		antigravityCapabilityCache[key] = entry
		antigravityCapabilityMu.Unlock()

		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()

		if GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
			t.Fatal("stale gemini-3-flash was NOT revoked when v1internal lacked models and v1alpha disabled all items")
		}
	})
}

type customNonHTTPTransportRoundTripper struct {
	calls atomic.Int32
}

func (rt *customNonHTTPTransportRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	rt.calls.Add(1)
	return &http.Response{
		StatusCode: http.StatusTeapot,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("leaked to DefaultTransport")),
	}, nil
}

func TestNewAntigravityAICodeProbeTokenClientIsolatedWhenDefaultTransportIsCustom(t *testing.T) {
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(resetAntigravityAICodeProbeCaches)

	customRT := &customNonHTTPTransportRoundTripper{}
	origDefault := http.DefaultTransport
	http.DefaultTransport = customRT
	t.Cleanup(func() { http.DefaultTransport = origDefault })

	client, cleanup, errClient := newAntigravityAICodeProbeTokenClient("")
	if errClient != nil {
		t.Fatalf("newAntigravityAICodeProbeTokenClient() error = %v", errClient)
	}
	t.Cleanup(cleanup)

	if client == nil || client.Transport == nil {
		t.Fatalf("expected non-nil client and isolated Transport, got client=%v", client)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("client.Transport = %T, want non-nil *http.Transport", client.Transport)
	}
	if tr.ForceAttemptHTTP2 {
		t.Fatal("ForceAttemptHTTP2 = true, want false")
	}
	if tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 {
		t.Fatalf("TLSNextProto = %#v, want non-nil empty map", tr.TLSNextProto)
	}
	if tr.TLSClientConfig == nil || len(tr.TLSClientConfig.NextProtos) != 1 || tr.TLSClientConfig.NextProtos[0] != "http/1.1" {
		t.Fatalf("TLSClientConfig.NextProtos = %#v, want [http/1.1]", tr.TLSClientConfig)
	}
	if tr.Protocols == nil || !tr.Protocols.HTTP1() || tr.Protocols.HTTP2() {
		t.Fatalf("Protocols = %+v, want HTTP/1.1 only", tr.Protocols)
	}

	// Verify actual token exchange bypasses the custom process-wide http.DefaultTransport.
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"isolated-tok-ok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

	tok, status, errTok := acquireAntigravityAICodeAccessToken(t.Context(), "cred-isolated-rt", "refresh-isolated-rt", "")
	if errTok != nil || status != sdkauth.AntigravityProbeStatusSuccess || tok != "isolated-tok-ok" {
		t.Fatalf("acquireAntigravityAICodeAccessToken() = (%q, %v, %v), want (isolated-tok-ok, Success, nil)", tok, status, errTok)
	}
	if customRT.calls.Load() != 0 {
		t.Fatalf("downscoped token exchange leaked %d request(s) to custom http.DefaultTransport", customRT.calls.Load())
	}
}

func TestAntigravityModelProbeExcludesCanonicalIPv6AICodeGateway(t *testing.T) {
	t.Run("filter_canonicalizes_compressed_expanded_ipv6_and_ipv4_mapped_ipv6", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			candidates   []string
			aicodeTarget string
			want         []string
		}{
			{
				name: "compressed_vs_expanded_ipv6_loopback_same_port",
				candidates: []string{
					"http://[::1]:8443",
					"http://[0:0:0:0:0:0:0:1]:8443",
					"https://ccpa.example.com/",
				},
				aicodeTarget: "http://[0000:0000:0000:0000:0000:0000:0000:0001]:8443",
				want:         []string{"https://ccpa.example.com"},
			},
			{
				name: "compressed_vs_expanded_global_ipv6_default_https_port",
				candidates: []string{
					"https://[2001:db8::1]",
					"https://[2001:0DB8:0000:0000:0000:0000:0000:0001]:443",
					"https://ccpa.example.com",
				},
				aicodeTarget: "https://[2001:0db8:0000:0000:0000:0000:0000:0001]",
				want:         []string{"https://ccpa.example.com"},
			},
			{
				name: "global_ipv6_different_ports_remain_distinct",
				candidates: []string{
					"https://[2001:db8::1]:8443",
					"https://[2001:0db8:0000:0000:0000:0000:0000:0001]:9443",
				},
				aicodeTarget: "https://[2001:0db8:0000:0000:0000:0000:0000:0001]:8443",
				want:         []string{"https://[2001:0db8:0000:0000:0000:0000:0000:0001]:9443"},
			},
			{
				name: "ipv4_mapped_ipv6_matches_ipv4_literal",
				candidates: []string{
					"https://[::ffff:203.0.113.10]:8443",
					"https://203.0.113.10:8443",
					"https://ccpa.example.com",
				},
				aicodeTarget: "https://203.0.113.10:8443",
				want:         []string{"https://ccpa.example.com"},
			},
			{
				name: "all_ipv6_candidates_excluded_falls_back_to_ccpa_default",
				candidates: []string{
					"https://[2001:db8::1]",
					"https://[2001:0db8:0000:0000:0000:0000:0000:0001]:443",
				},
				aicodeTarget: "https://[2001:db8::1]:443",
				want:         []string{antigravityModelBaseURLDaily},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := filterNonAICodeProbeBaseURLs(tc.candidates, tc.aicodeTarget)
				if !slices.Equal(got, tc.want) {
					t.Fatalf("filterNonAICodeProbeBaseURLs(%v, %q) = %v, want %v", tc.candidates, tc.aicodeTarget, got, tc.want)
				}
			})
		}
	})

	t.Run("end_to_end_probe_excludes_expanded_ipv6_loopback_gateway_from_v1internal", func(t *testing.T) {
		ln, errListen := net.Listen("tcp6", "[::1]:0")
		if errListen != nil {
			t.Skipf("IPv6 loopback unavailable in test environment: %v", errListen)
		}
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")

		const (
			fullScopeToken  = "full-scope-ipv6-secret"
			downscopedToken = "downscoped-ipv6-tok"
		)

		var gwAICodeHits, ccpaHits atomic.Int32
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`, downscopedToken)
		}))
		t.Cleanup(tokenSrv.Close)

		gwSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if gotAuth := r.Header.Get("Authorization"); gotAuth == "Bearer "+fullScopeToken || r.URL.Path == sdkauth.AntigravityModelsPath {
				t.Errorf("IPv6 AICode gateway received forbidden v1internal/full-scope request: path=%s auth=%q", r.URL.Path, gotAuth)
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			gwAICodeHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-ipv6-gw"]}},"availableExperiences":[{"name":"exp-ipv6-gw","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}]}`)
		}))
		gwSrv.Listener = ln
		gwSrv.Start()
		t.Cleanup(gwSrv.Close)

		_, gwPort, errSplit := net.SplitHostPort(ln.Addr().String())
		if errSplit != nil {
			t.Fatalf("SplitHostPort(%q) error = %v", ln.Addr().String(), errSplit)
		}
		compressedGWURL := fmt.Sprintf("http://[::1]:%s", gwPort)
		expandedGWURL := fmt.Sprintf("http://[0:0:0:0:0:0:0:1]:%s", gwPort)

		ccpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ccpaHits.Add(1)
			if gotAuth := r.Header.Get("Authorization"); gotAuth != "Bearer "+fullScopeToken {
				t.Errorf("CCPA Authorization = %q, want Bearer %s", gotAuth, fullScopeToken)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(ccpaSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
		t.Setenv("AICODE_ENDPOINT_URL", expandedGWURL)

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "auto"
		svc := &Service{cfg: cfg, coreManager: manager}
		cred := antigravityTestAuth("ipv6-gw-isolation", compressedGWURL)
		cred.Attributes = map[string]string{
			"base_urls": compressedGWURL + "," + ccpaSrv.URL,
		}
		cred.Metadata["access_token"] = fullScopeToken
		cred.Metadata["refresh_token"] = "refresh-ipv6-gw"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

		svc.registerModelsForAuth(t.Context(), auth)
		svc.WaitAntigravityProbes()

		if gwAICodeHits.Load() != 1 || ccpaHits.Load() != 1 {
			t.Fatalf("hits gwAICode=%d ccpa=%d, want 1/1", gwAICodeHits.Load(), ccpaHits.Load())
		}
		sel := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", cfg)
		if sel.Enum != "MODEL_PLACEHOLDER_M18" || sel.AICodeExperience != "exp-ipv6-gw" {
			t.Fatalf("selection = %+v", sel)
		}
	})
}

func TestAntigravityAccessTokenOnlyCredentialSwitchDoesNotInheritHintsOrCache(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	baseTime := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	origNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return baseTime }
	t.Cleanup(func() { antigravityNowFunc = origNow })

	var failAcctB atomic.Bool
	var acctAHits, acctBHits atomic.Int32
	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer access-only-account-A":
			acctAHits.Add(1)
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}},"deprecatedModelIds":{"gemini-old-a":{"newModelId":"gemini-3-flash"}}}`)
		case "Bearer access-only-account-B":
			acctBHits.Add(1)
			if failAcctB.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3.1-flash-lite":{"model":"MODEL_PLACEHOLDER_M99"}}}`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(v1internalSrv.Close)

	manager := coreauth.NewManager(nil, nil, nil)
	svc := &Service{cfg: &config.Config{}, coreManager: manager}

	// Phase 1: Access-token-only Account A (no refresh_token) probes and persists hints.
	credA := antigravityTestAuth("access-only-switch", v1internalSrv.URL)
	credA.Metadata["access_token"] = "access-only-account-A"
	credA.Metadata["project_id"] = "shared-access-only-project"
	delete(credA.Metadata, "refresh_token")

	authA, errReg := manager.Register(t.Context(), credA)
	if errReg != nil {
		t.Fatalf("Register(A) error = %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(authA.ID) })

	svc.registerModelsForAuth(t.Context(), authA)
	svc.WaitAntigravityProbes()

	persistedA, okA := manager.GetByID(authA.ID)
	if !okA || persistedA == nil {
		t.Fatal("Account A missing from manager")
	}
	rawHintsA, hasHintsA := persistedA.Metadata[antigravityPersistedHintsMetaKey].(map[string]any)
	if !hasHintsA || rawHintsA == nil {
		t.Fatal("access-token-only Account A did not persist antigravity_capability_hints")
	}
	grantFPA, _ := rawHintsA["grant_fingerprint"].(string)
	wantFPA := coreauth.AntigravityCredentialGrantFingerprint("", "access-only-account-A")
	if grantFPA != wantFPA || strings.Contains(grantFPA, "access-only-account-A") {
		t.Fatalf("persisted grant_fingerprint = %q, want %q", grantFPA, wantFPA)
	}

	// Same access_token hits cache without re-probing.
	hitsABefore := acctAHits.Load()
	sameHints := svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), persistedA)
	if _, ok := sameHints.ModelIDs["gemini-3-flash"]; !ok || acctAHits.Load() != hitsABefore {
		t.Fatalf("same access_token reload failed cache hit: hints=%+v hits=%d->%d", sameHints, hitsABefore, acctAHits.Load())
	}

	// Phase 2: Switch same auth ID to access-token-only Account B (no refresh_token).
	// Neither Manager.Update nor prepareCoreAuthForModelRegistration may carry over Account A's hints.
	failAcctB.Store(true)
	incomingB := persistedA.Clone()
	incomingB.Metadata["access_token"] = "access-only-account-B"
	delete(incomingB.Metadata, antigravityPersistedHintsMetaKey)

	updatedB, errUpdate := manager.Update(t.Context(), incomingB)
	if errUpdate != nil {
		t.Fatalf("Update(B) error = %v", errUpdate)
	}
	if _, leaked := updatedB.Metadata[antigravityPersistedHintsMetaKey]; leaked {
		t.Fatal("Manager.Update carried Account A's antigravity_capability_hints onto access-token-only Account B")
	}

	// Re-register Account A's persisted hints back into manager to test prepareCoreAuthForModelRegistration carryover guard too.
	restoreA := updatedB.Clone()
	restoreA.Metadata["access_token"] = "access-only-account-A"
	restoreA.Metadata[antigravityPersistedHintsMetaKey] = rawHintsA
	if _, errRestore := manager.Update(t.Context(), restoreA); errRestore != nil {
		t.Fatalf("restore Account A failed: %v", errRestore)
	}
	incomingViaPrepareB := restoreA.Clone()
	incomingViaPrepareB.Metadata["access_token"] = "access-only-account-B"
	delete(incomingViaPrepareB.Metadata, antigravityPersistedHintsMetaKey)
	preparedB := svc.prepareCoreAuthForModelRegistration(t.Context(), incomingViaPrepareB)
	if preparedB == nil {
		t.Fatal("prepareCoreAuthForModelRegistration(B) returned nil")
	}
	if _, leaked := preparedB.Metadata[antigravityPersistedHintsMetaKey]; leaked {
		t.Fatal("prepareCoreAuthForModelRegistration carried Account A's antigravity_capability_hints onto access-token-only Account B")
	}

	// In-memory cache key MUST differ: Account B must NOT inherit Account A's cached model and must probe Account B.
	if svc.antigravityCapabilityKey(restoreA) == svc.antigravityCapabilityKey(preparedB) {
		t.Fatal("access-token-only Account A and Account B collided on the same capability cache key")
	}
	staleMetaB := preparedB.Clone()
	staleMetaB.Metadata[antigravityPersistedHintsMetaKey] = rawHintsA
	if cachedB := svc.cachedAntigravityHints(staleMetaB); cachedB.ModelIDs != nil {
		t.Fatalf("Account B inherited Account A persisted hints from metadata: %+v", cachedB)
	}
	fetchedFailB := svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), staleMetaB)
	if fetchedFailB.ModelIDs != nil || acctBHits.Load() != 1 {
		t.Fatalf("Account B on failed probe: hints=%+v acctBHits=%d, want nil ModelIDs and 1 probe", fetchedFailB, acctBHits.Load())
	}

	// When Account B succeeds, it gets Account B's own catalog instead of Account A's.
	failAcctB.Store(false)
	keyB := svc.antigravityCapabilityKey(preparedB)
	antigravityCapabilityMu.Lock()
	delete(antigravityAuthFailureCache, antigravityTokenFailureKey(keyB, "access-only-account-B"))
	antigravityCapabilityMu.Unlock()
	fetchedOkB := svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), preparedB)
	if _, hasB := fetchedOkB.ModelIDs["gemini-3.1-flash-lite"]; !hasB || len(fetchedOkB.ModelIDs) != 1 {
		t.Fatalf("Account B catalog = %+v, want only gemini-3.1-flash-lite", fetchedOkB.ModelIDs)
	}
}

func TestAntigravityRouteChangeBothProbesFailClearsStaleRouteSnapshotAndSameRouteRetains(t *testing.T) {
	for _, storeMode := range []string{"memory", "local-kv"} {
		t.Run(storeMode, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(func() {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
			})
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Fatal(errShutdown)
			}
			if storeMode == "local-kv" {
				if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "route-fail-clear.db")); errConfigure != nil {
					t.Fatal(errConfigure)
				}
			}
			t.Cleanup(func() {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Error(errShutdown)
				}
			})
			t.Setenv("USE_AICODE", "")

			currentTime := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
			origNow := antigravityNowFunc
			antigravityNowFunc = func() time.Time { return currentTime }
			t.Cleanup(func() { antigravityNowFunc = origNow })

			var failRouteA, failV1Internal atomic.Bool
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"access_token":"aicode-route-fail-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
			}))
			t.Cleanup(tokenSrv.Close)

			routeASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if failRouteA.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"tier-route-a"}]}`)
					return
				}
				_, _ = fmt.Fprint(w, `{
					"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-route-a"]}},
					"experimentConfig": {"experimentFlags": [{"name": "use-aicode-jetski-endpoint", "boolValue": true}]},
					"availableExperiences": [{"name": "exp-route-a", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
				}`)
			}))
			t.Cleanup(routeASrv.Close)

			routeBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			t.Cleanup(routeBSrv.Close)

			v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if failV1Internal.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
			}))
			t.Cleanup(v1internalSrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

			manager := coreauth.NewManager(nil, nil, nil)
			cfg := &config.Config{}
			cfg.Antigravity.AICodeEndpointMode = "v1alpha"
			svc := &Service{cfg: cfg, coreManager: manager}
			cred := antigravityTestAuth("route-fail-clear-"+storeMode, v1internalSrv.URL)
			cred.Metadata["refresh_token"] = "refresh-route-fail-" + storeMode
			auth, errReg := manager.Register(t.Context(), cred)
			if errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

			// Phase 1: Route A succeeds and publishes snapshot + registers Route-A-only model.
			t.Setenv("AICODE_ENDPOINT_URL", routeASrv.URL)
			svc.registerModelsForAuth(t.Context(), auth)
			svc.WaitAntigravityProbes()

			if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
				t.Fatal("Phase 1 (Route A) did not register Route-A-only model gemini-3-flash")
			}
			selA := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", cfg)
			if selA.AICodeExperience != "exp-route-a" || selA.AICodeUserTier != "tier-route-a" || !selA.AICodeJetskiEnabled || !selA.AICodeFlagsLoaded {
				t.Fatalf("Phase 1 (Route A) selection = %+v", selA)
			}

			// Phase 2: Same-route transient failure (Route A, BOTH v1internal and v1alpha 503) -> MUST preserve Route A snapshot & models.
			failRouteA.Store(true)
			failV1Internal.Store(true)
			currentTime = currentTime.Add(antigravityCapabilityCacheTTL + time.Minute)
			svc.refreshAntigravityModels(t.Context())
			svc.WaitAntigravityProbes()

			if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
				t.Fatal("Phase 2 (same-route transient failure) dropped Route A model from registry")
			}
			selSameRouteFail := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", cfg)
			if selSameRouteFail.AICodeExperience != "exp-route-a" || selSameRouteFail.AICodeUserTier != "tier-route-a" || !selSameRouteFail.AICodeJetskiEnabled || !selSameRouteFail.AICodeFlagsLoaded {
				t.Fatalf("Phase 2 (same-route transient failure) lost Route A snapshot: %+v", selSameRouteFail)
			}
			snapSameRoute, okSameSnap := manager.LookupAntigravityAICodeSnapshot(t.Context(), auth)
			if !okSameSnap || snapSameRoute.UserTier != "tier-route-a" || snapSameRoute.Experiences["gemini-3-flash"] != "exp-route-a" {
				t.Fatalf("Phase 2 LookupAntigravityAICodeSnapshot = (%+v, %v), want Route A retained", snapSameRoute, okSameSnap)
			}

			// Phase 3: Switch to Route B -> even before probing completes, SelectAntigravityModel with cfg rejects Route A's AICode metadata.
			t.Setenv("AICODE_ENDPOINT_URL", routeBSrv.URL)
			selBeforeProbeB := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", cfg)
			if selBeforeProbeB.AICodeExperience != "" || selBeforeProbeB.AICodeUserTier != "" || selBeforeProbeB.AICodeJetskiEnabled || selBeforeProbeB.AICodeFlagsLoaded {
				t.Fatalf("Phase 3 (pre-probe Route B) leaked Route A metadata: %+v", selBeforeProbeB)
			}

			// Phase 4: Probe Route B where BOTH v1internal and v1alpha fail (503) -> MUST NOT hydrate Route A persisted
			// hints into Route B cache, MUST retract Route-A-only models from the registry, and MUST clear stale KV/LRU snapshot.
			svc.refreshAntigravityModels(t.Context())
			svc.WaitAntigravityProbes()

			keyB := svc.antigravityCapabilityKey(auth)
			antigravityCapabilityMu.RLock()
			entryB := antigravityCapabilityCache[keyB]
			antigravityCapabilityMu.RUnlock()
			if entryB.hints.ModelIDs != nil {
				t.Fatalf("Phase 4 (Route B both probes failed) hydrated Route A persisted hints into Route B cache: %+v", entryB.hints.ModelIDs)
			}
			if GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
				t.Fatal("Phase 4 (Route B both probes failed) exposed Route-A-only model gemini-3-flash in GlobalModelRegistry")
			}
			selAfterFailB := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
			if selAfterFailB.AICodeExperience != "" || selAfterFailB.AICodeUserTier != "" || selAfterFailB.AICodeJetskiEnabled || selAfterFailB.AICodeFlagsLoaded {
				t.Fatalf("Phase 4 (Route B both probes failed) leaked Route A metadata via SelectAntigravityModel: %+v", selAfterFailB)
			}
			if snapAfterFailB, okAfterFailB := manager.LookupAntigravityAICodeSnapshot(t.Context(), auth); okAfterFailB && !snapAfterFailB.IsEmpty() {
				t.Fatalf("Phase 4 (Route B both probes failed) leaked Route A metadata via LookupAntigravityAICodeSnapshot: %+v", snapAfterFailB)
			}

			// Phase 5: Cold restart on Route B while Route A's persisted hints remain in auth.Metadata ->
			// MUST NOT hydrate Route A hints or register Route-A-only models when Route B probes fail.
			GlobalModelRegistry().UnregisterClient(auth.ID)
			resetAntigravityCapabilityCache()
			persistedAuth, okPersisted := manager.GetByID(auth.ID)
			if !okPersisted || persistedAuth == nil {
				t.Fatal("Phase 5: persisted auth missing from manager")
			}
			if _, hasMetaHints := persistedAuth.Metadata[antigravityPersistedHintsMetaKey]; !hasMetaHints {
				t.Fatal("Phase 5: expected Route A persisted hints present in auth.Metadata before cold restart")
			}
			if cachedB := svc.cachedAntigravityHints(persistedAuth); cachedB.ModelIDs != nil {
				t.Fatalf("Phase 5: cachedAntigravityHints hydrated Route A persisted hints on Route B: %+v", cachedB.ModelIDs)
			}
			svc.registerModelsForAuth(t.Context(), persistedAuth)
			svc.WaitAntigravityProbes()
			if GlobalModelRegistry().ClientSupportsModel(persistedAuth.ID, "gemini-3-flash") {
				t.Fatal("Phase 5 (cold restart on Route B, dual probe failure) exposed Route-A-only model in GlobalModelRegistry")
			}
		})
	}
}

func TestAntigravityEffectiveCCPAEndpointDrivesCacheKeyAfterAICodeHostFilter(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	t.Setenv("USE_AICODE", "")

	baseTime := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	origNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return baseTime }
	t.Cleanup(func() { antigravityNowFunc = origNow })

	var gwHits, ccpaAHits, ccpaBHits atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"aicode-ccpa-key-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)

	aicodeGWSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == sdkauth.AntigravityModelsPath {
			t.Errorf("AICode gateway unexpectedly received v1internal probe %s", r.URL.Path)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		gwHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
	}))
	t.Cleanup(aicodeGWSrv.Close)

	ccpaASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ccpaAHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
	}))
	t.Cleanup(ccpaASrv.Close)

	ccpaBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ccpaBHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3.1-flash-lite":{"model":"MODEL_PLACEHOLDER_M99"}}}`)
	}))
	t.Cleanup(ccpaBSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
	t.Setenv("AICODE_ENDPOINT_URL", aicodeGWSrv.URL)

	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = "auto"
	svc := &Service{cfg: cfg, coreManager: manager}

	// Phase 1: [AICode-GW, CCPA-A] -> probes CCPA-A and persists CCPA-A as effective endpoint.
	cred := antigravityTestAuth("effective-ccpa-key", aicodeGWSrv.URL)
	cred.Attributes = map[string]string{
		"base_urls": aicodeGWSrv.URL + "," + ccpaASrv.URL,
	}
	cred.Metadata["refresh_token"] = "refresh-effective-ccpa"
	authA, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(authA.ID) })

	svc.registerModelsForAuth(t.Context(), authA)
	svc.WaitAntigravityProbes()

	if ccpaAHits.Load() != 1 || ccpaBHits.Load() != 0 {
		t.Fatalf("Phase 1 hits ccpaA=%d ccpaB=%d, want 1/0", ccpaAHits.Load(), ccpaBHits.Load())
	}
	if !GlobalModelRegistry().ClientSupportsModel(authA.ID, "gemini-3-flash") {
		t.Fatal("Phase 1 missing gemini-3-flash from CCPA-A")
	}
	persistedA, _ := manager.GetByID(authA.ID)
	rawHintsA, _ := persistedA.Metadata[antigravityPersistedHintsMetaKey].(map[string]any)
	if gotEP, _ := rawHintsA["endpoint"].(string); gotEP != ccpaASrv.URL {
		t.Fatalf("persisted endpoint = %q, want effective CCPA-A URL %q", gotEP, ccpaASrv.URL)
	}

	// Phase 2: Switch to [AICode-GW, CCPA-B] WITHIN TTL -> cache key MUST change and probe CCPA-B immediately!
	updatedB := persistedA.Clone()
	updatedB.Attributes["base_urls"] = aicodeGWSrv.URL + "," + ccpaBSrv.URL
	authB, errUpdate := manager.Update(t.Context(), updatedB)
	if errUpdate != nil {
		t.Fatalf("Update() error = %v", errUpdate)
	}
	if svc.antigravityCapabilityKey(persistedA) == svc.antigravityCapabilityKey(authB) {
		t.Fatal("[AICode-GW, CCPA-A] and [AICode-GW, CCPA-B] collided on the same capability cache key")
	}

	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()

	if ccpaBHits.Load() != 1 {
		t.Fatalf("Phase 2 ccpaBHits = %d, want 1 (must not reuse CCPA-A cache entry)", ccpaBHits.Load())
	}
	if !GlobalModelRegistry().ClientSupportsModel(authB.ID, "gemini-3.1-flash-lite") || GlobalModelRegistry().ClientSupportsModel(authB.ID, "gemini-3-flash") {
		t.Fatal("Phase 2 did not replace CCPA-A catalog with CCPA-B catalog")
	}
	if gwHits.Load() < 2 {
		t.Fatalf("expected AICode gateway probed for both effective routes, gwHits=%d", gwHits.Load())
	}
}

func TestAntigravityAICodeUserTierPreservationScopedByResolvedProdVsPreprodEndpoint(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "tier-provenance.db")); errConfigure != nil {
		t.Fatal(errConfigure)
	}
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Error(errShutdown)
		}
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var promoteToPreprod atomic.Bool
	// 0 = 503 transient error, 1 = 200 "PREPROD-ULTRA"
	var preprodLicenseMode atomic.Int32

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"aicode-tier-prov-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)

	prodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
			_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"PRO"}]}`)
			return
		}
		if promoteToPreprod.Load() {
			_, _ = fmt.Fprint(w, `{
				"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-prod-redirect"]}},
				"experimentConfig": {"experimentFlags": [
					{"name": "use-aicode-preprod-endpoint", "boolValue": true},
					{"name": "use-aicode-fetch-licenses", "boolValue": true}
				]},
				"availableExperiences": [{"name": "exp-prod-redirect", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
			}`)
			return
		}
		_, _ = fmt.Fprint(w, `{
			"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-prod-r1"]}},
			"experimentConfig": {"experimentFlags": [
				{"name": "use-aicode-jetski-endpoint", "boolValue": true},
				{"name": "use-aicode-preprod-endpoint", "boolValue": false},
				{"name": "use-aicode-fetch-licenses", "boolValue": true}
			]},
			"availableExperiences": [{"name": "exp-prod-r1", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
		}`)
	}))
	t.Cleanup(prodSrv.Close)

	preprodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
			if preprodLicenseMode.Load() == 0 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"PREPROD-ULTRA"}]}`)
			return
		}
		_, _ = fmt.Fprint(w, `{
			"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-preprod-active"]}},
			"experimentConfig": {"experimentFlags": [
				{"name": "use-aicode-preprod-endpoint", "boolValue": true},
				{"name": "use-aicode-fetch-licenses", "boolValue": true}
			]},
			"availableExperiences": [{"name": "exp-preprod-active", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
		}`)
	}))
	t.Cleanup(preprodSrv.Close)

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	origProdEP := antigravityAICodeProdEndpoint
	origPreprodEP := antigravityAICodePreprodEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	antigravityAICodeProdEndpoint = prodSrv.URL
	antigravityAICodePreprodEndpoint = preprodSrv.URL
	t.Cleanup(func() {
		antigravityAICodeTokenEndpoint = origTokenEP
		antigravityAICodeProdEndpoint = origProdEP
		antigravityAICodePreprodEndpoint = origPreprodEP
	})

	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = "auto"
	svc := &Service{cfg: cfg, coreManager: manager}
	cred := antigravityTestAuth("tier-provenance-auth", v1internalSrv.URL)
	cred.Metadata["refresh_token"] = "refresh-tier-provenance"
	auth, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	expireCache := func() {
		key := svc.antigravityCapabilityKey(auth)
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[key]
		entry.expiresAt = time.Time{}
		antigravityCapabilityCache[key] = entry
		antigravityCapabilityMu.Unlock()
	}

	// Round 1: Stays on prod; prod fetchLicenses returns "PRO".
	svc.registerModelsForAuth(t.Context(), auth)
	svc.WaitAntigravityProbes()
	sel1 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", cfg)
	if sel1.AICodeExperience != "exp-prod-r1" || sel1.AICodePreprodEnabled || sel1.AICodeUserTier != "PRO" {
		t.Fatalf("Round 1 (prod) selection = %+v, want exp-prod-r1 Preprod=false UserTier=PRO", sel1)
	}

	// Round 2: Promotes prod -> preprod; preprod fetchLicenses returns 503.
	// MUST NOT merge "PRO" from prod into the preprod snapshot!
	promoteToPreprod.Store(true)
	preprodLicenseMode.Store(0)
	expireCache()
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	sel2 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", cfg)
	if sel2.AICodeExperience != "exp-preprod-active" || !sel2.AICodePreprodEnabled || sel2.AICodeUserTier != "" {
		t.Fatalf("Round 2 (prod->preprod + preprod fetchLicenses 503) leaked prod UserTier: %+v", sel2)
	}

	// Round 3: Preprod fetchLicenses succeeds with "PREPROD-ULTRA".
	preprodLicenseMode.Store(1)
	expireCache()
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	sel3 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", cfg)
	if sel3.AICodeUserTier != "PREPROD-ULTRA" || !sel3.AICodePreprodEnabled {
		t.Fatalf("Round 3 (preprod licenses 200) selection = %+v, want PREPROD-ULTRA", sel3)
	}

	// Round 4: Stays on preprod and preprod fetchLicenses returns 503 -> same resolved endpoint preserves "PREPROD-ULTRA".
	preprodLicenseMode.Store(0)
	expireCache()
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	sel4 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", cfg)
	if sel4.AICodeUserTier != "PREPROD-ULTRA" || !sel4.AICodePreprodEnabled {
		t.Fatalf("Round 4 (same preprod endpoint transient 503) lost PREPROD-ULTRA: %+v", sel4)
	}
}

func TestAntigravityUserTierEndpointWithCredentialsNeverPersistedRaw(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "cred-ep.db")); errConfigure != nil {
		t.Fatal(errConfigure)
	}
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Error(errShutdown)
		}
	})
	t.Setenv("USE_AICODE", "")

	var failLicenses atomic.Bool
	var alphaCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"aicode-cred-ep-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
	}))
	t.Cleanup(tokenSrv.Close)

	aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		alphaCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.User != nil || r.Header.Get("Authorization") != "Bearer aicode-cred-ep-tok" {
			t.Error("AICode probe used unexpected URL credentials or bearer")
		}
		if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
			if failLicenses.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"PRO"}]}`)
			return
		}
		_, _ = fmt.Fprint(w, `{
			"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-cred-gw"]}},
			"experimentConfig": {"experimentFlags": [{"name": "use-aicode-fetch-licenses", "boolValue": true}]},
			"availableExperiences": [{"name": "exp-cred-gw", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
		}`)
	}))
	t.Cleanup(aicodeSrv.Close)

	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	parsedGW, errParse := url.Parse(aicodeSrv.URL)
	if errParse != nil {
		t.Fatalf("url.Parse(%q) error = %v", aicodeSrv.URL, errParse)
	}
	parsedGW.User = url.UserPassword("alice", "secretpass")
	aicodeURLWithCreds := parsedGW.String()
	wantEPFP := coreauth.AntigravityAICodeEndpointFingerprint(aicodeURLWithCreds)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
	// Reject the credential-bearing override; pin the normal origin to a trusted loopback fixture.
	origProdEP := antigravityAICodeProdEndpoint
	antigravityAICodeProdEndpoint = aicodeSrv.URL
	t.Cleanup(func() { antigravityAICodeProdEndpoint = origProdEP })
	t.Setenv("AICODE_ENDPOINT_URL", aicodeURLWithCreds)
	logHook := captureSupersededRegistrationLogs(t)

	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = "v1alpha"
	svc := &Service{cfg: cfg, coreManager: manager}
	cred := antigravityTestAuth("cred-ep-fingerprint", v1internalSrv.URL)
	cred.Metadata["refresh_token"] = "refresh-cred-ep-fingerprint"
	if endpoint, explicit := resolveAntigravityAICodeProbeBaseURL(cred); explicit || endpoint != aicodeSrv.URL {
		t.Fatal("credential-bearing override was not rejected")
	}
	if wantEPFP != coreauth.AntigravityAICodeEndpointFingerprint(aicodeSrv.URL) {
		t.Fatal("URL credentials affected the endpoint fingerprint")
	}
	auth, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	// Round 1: fetchConfig + fetchLicenses succeed; persisted hints & KV must only store sha256 fingerprint.
	svc.registerModelsForAuth(t.Context(), auth)
	svc.WaitAntigravityProbes()

	persisted, okPersisted := manager.GetByID(auth.ID)
	if !okPersisted || persisted == nil {
		t.Fatal("persisted auth missing")
	}
	rawHintsMap, okHints := persisted.Metadata[antigravityPersistedHintsMetaKey].(map[string]any)
	if !okHints || rawHintsMap == nil {
		t.Fatal("antigravity_capability_hints missing from persisted auth metadata")
	}
	hintsBytes, errMarshal := json.Marshal(rawHintsMap)
	if errMarshal != nil {
		t.Fatalf("json.Marshal(hints) error = %v", errMarshal)
	}
	if strings.Contains(string(hintsBytes), "alice") || strings.Contains(string(hintsBytes), "secretpass") {
		t.Fatalf("auth metadata persisted hints leaked userinfo: %s", string(hintsBytes))
	}
	if gotMetaEP, _ := rawHintsMap["aicode_user_tier_endpoint"].(string); gotMetaEP != wantEPFP {
		t.Fatalf("auth metadata aicode_user_tier_endpoint = %q, want %q", gotMetaEP, wantEPFP)
	}

	client, active, errClient := kvstore.CurrentKVClient()
	if errClient != nil || !active {
		t.Fatalf("CurrentKVClient() active=%v err=%v", active, errClient)
	}
	kvKey := "antigravity:model-enums:local:v1:" + kvstore.HashKeyPart(auth.ID)
	rawKV, found, errGet := client.KVGet(t.Context(), kvKey)
	if errGet != nil || !found {
		t.Fatalf("KVGet() = (%v, %v), want found", found, errGet)
	}
	if strings.Contains(string(rawKV), "alice") || strings.Contains(string(rawKV), "secretpass") {
		t.Fatalf("KV snapshot leaked userinfo: %s", string(rawKV))
	}
	if gotKVEP := ojson.GetBytes(rawKV, "aicodeUserTierEndpoint").Str; gotKVEP != wantEPFP {
		t.Fatalf("KV aicodeUserTierEndpoint = %q, want %q", gotKVEP, wantEPFP)
	}

	// KV reuse must distinguish the publication cache key from the dispatch fingerprint.
	otherProxy := persisted.Clone()
	otherProxy.ProxyURL = tokenSrv.URL
	otherKey := svc.antigravityCapabilityKey(otherProxy)
	snapshotFP := svc.antigravitySnapshotRouteFingerprint(persisted)
	key := svc.antigravityCapabilityKey(persisted)
	if svc.antigravitySnapshotRouteFingerprint(otherProxy) != snapshotFP || otherKey == key {
		t.Fatal("proxy change did not isolate the capability cache from the KV dispatch fingerprint")
	}
	otherRouteFP := antigravityCapabilityRouteFingerprintWithAICode(otherProxy, otherProxy.ProxyURL, resolveAntigravityModelUserAgent(otherProxy), "v1alpha")
	if _, ok := svc.lookupVerifiedPriorAICodeMetadata(t.Context(), otherProxy, otherKey, otherRouteFP, snapshotFP); ok {
		t.Fatal("a different proxy inherited tier information from the prior KV owner")
	}

	// Round 2: A 503 on fetchLicenses may preserve PRO from KV owned by this exact scope.
	failLicenses.Store(true)
	antigravityCapabilityMu.Lock()
	entry := antigravityCapabilityCache[key]
	entry.expiresAt = time.Time{}
	stripAntigravityAICodeMetadata(&entry.hints)
	entry.snapshotAICodeMeta = nil
	antigravityCapabilityCache[key] = entry
	antigravityCapabilityMu.Unlock()
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()

	sel2 := coreauth.SelectAntigravityModel(t.Context(), persisted, "gemini-3-flash", "", cfg)
	for _, entry := range logHook.AllEntries() {
		logged := fmt.Sprint(entry.Message, entry.Data)
		if strings.Contains(logged, "alice") || strings.Contains(logged, "secretpass") {
			t.Fatal("catalog probe logged endpoint credentials")
		}
	}
	if sel2.AICodeUserTier != "PRO" {
		t.Fatalf("Round 2 transient fetchLicenses 503 did not preserve UserTier via endpoint fingerprint: %+v", sel2)
	}

	// An explicit scope denial must invalidate even a warm successful catalog.
	current, _ := manager.GetByID(auth.ID)
	current.Metadata["aicode_scope_granted"] = false
	denied, errUpdate := manager.Update(t.Context(), current)
	if errUpdate != nil {
		t.Fatal(errUpdate)
	}
	if warm := svc.cachedAntigravityHints(denied); !warm.strictAICodeDenial || warm.ModelIDs != nil || warm.hasAICodeMetadata() {
		t.Fatalf("warm cache ignored explicit scope denial: %+v", warm)
	}
	before := alphaCalls.Load()
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	if alphaCalls.Load() != before || GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
		t.Fatal("explicit scope denial retained authorization or contacted the endpoint")
	}
	if _, foundKV := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), denied); foundKV {
		t.Fatal("explicit scope denial retained stale KV metadata")
	}
}

func TestAntigravityAICodeGatewayLeadingZeroPortExcludedFromV1InternalProbes(t *testing.T) {
	const (
		regularOAuthToken = "regular-oauth-access-token-secret"
		aicodeDownscoped  = "aicode-downscoped-token"
	)
	for _, tc := range []struct {
		name                    string
		leadingZeroOnAICodeEnv  bool
		leadingZeroOnBaseURLsGW bool
	}{
		{
			name:                    "base_urls_leading_zero_vs_canonical_aicode_env",
			leadingZeroOnAICodeEnv:  false,
			leadingZeroOnBaseURLsGW: true,
		},
		{
			name:                    "canonical_base_urls_vs_leading_zero_aicode_env",
			leadingZeroOnAICodeEnv:  true,
			leadingZeroOnBaseURLsGW: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(func() {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
			})
			t.Setenv("USE_AICODE", "")

			var gwV1AlphaHits, gwV1InternalHits, gwRegularTokenLeaks, ccpaHits atomic.Int32

			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`, aicodeDownscoped)
			}))
			t.Cleanup(tokenSrv.Close)

			aicodeGWSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer "+regularOAuthToken {
					gwRegularTokenLeaks.Add(1)
				}
				if r.URL.Path == sdkauth.AntigravityModelsPath {
					gwV1InternalHits.Add(1)
					http.Error(w, "v1internal leaked to AICode gateway", http.StatusForbidden)
					return
				}
				gwV1AlphaHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
			}))
			t.Cleanup(aicodeGWSrv.Close)

			ccpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+regularOAuthToken {
					http.Error(w, "missing regular OAuth token", http.StatusUnauthorized)
					return
				}
				ccpaHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
			}))
			t.Cleanup(ccpaSrv.Close)

			parsedGW, errParse := url.Parse(aicodeGWSrv.URL)
			if errParse != nil {
				t.Fatalf("url.Parse(%q) error = %v", aicodeGWSrv.URL, errParse)
			}
			leadingZeroGWURL := fmt.Sprintf("%s://%s:0%s", parsedGW.Scheme, parsedGW.Hostname(), parsedGW.Port())

			aicodeEnvURL := aicodeGWSrv.URL
			if tc.leadingZeroOnAICodeEnv {
				aicodeEnvURL = leadingZeroGWURL
			}
			baseURLGW := aicodeGWSrv.URL
			if tc.leadingZeroOnBaseURLsGW {
				baseURLGW = leadingZeroGWURL
			}

			origTokenEP := antigravityAICodeTokenEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
			t.Setenv("AICODE_ENDPOINT_URL", aicodeEnvURL)

			manager := coreauth.NewManager(nil, nil, nil)
			cfg := &config.Config{}
			cfg.Antigravity.AICodeEndpointMode = "auto"
			svc := &Service{cfg: cfg, coreManager: manager}

			cred := antigravityTestAuth("leading-zero-gw-"+tc.name, baseURLGW)
			cred.Attributes = map[string]string{
				"base_urls": baseURLGW + "," + ccpaSrv.URL,
			}
			cred.Metadata["access_token"] = regularOAuthToken
			cred.Metadata["refresh_token"] = "refresh-leading-zero-" + tc.name
			auth, errReg := manager.Register(t.Context(), cred)
			if errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

			svc.registerModelsForAuth(t.Context(), auth)
			svc.WaitAntigravityProbes()

			if gwV1InternalHits.Load() != 0 {
				t.Fatalf("AICode gateway received %d v1internal probe(s), want 0", gwV1InternalHits.Load())
			}
			if gwRegularTokenLeaks.Load() != 0 {
				t.Fatalf("AICode gateway received regular OAuth access token %d time(s), want 0", gwRegularTokenLeaks.Load())
			}
			if ccpaHits.Load() != 1 {
				t.Fatalf("CCPA v1internal probe count = %d, want 1", ccpaHits.Load())
			}
			if gwV1AlphaHits.Load() == 0 {
				t.Fatal("expected AICode gateway to receive v1alpha probe with downscoped token")
			}
			if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
				t.Fatal("expected gemini-3-flash registered from CCPA probe")
			}
		})
	}
}

func TestAntigravityCCPAOnlyRouteSwitchBothProbesFailRevokesStaleModels(t *testing.T) {
	for _, mode := range []string{"v1alpha", "v1internal"} {
		t.Run(mode, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(func() {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
			})
			t.Setenv("USE_AICODE", "")

			var failAICode atomic.Bool
			var legacyHits atomic.Int32
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"access_token":"aicode-ccpa-switch-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
			}))
			t.Cleanup(tokenSrv.Close)

			aicodeGWSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
					_, _ = fmt.Fprint(w, `{"licenses":[]}`)
					return
				}
				if failAICode.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-flash"]}},"availableExperiences":[{"name":"exp-flash","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}]}`)
			}))
			t.Cleanup(aicodeGWSrv.Close)

			ccpaASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				legacyHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
			}))
			t.Cleanup(ccpaASrv.Close)

			ccpaBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				legacyHits.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			t.Cleanup(ccpaBSrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })
			if mode == "v1alpha" {
				t.Setenv("AICODE_ENDPOINT_URL", aicodeGWSrv.URL)
			} else {
				t.Setenv("AICODE_ENDPOINT_URL", "")
			}

			manager := coreauth.NewManager(nil, nil, nil)
			cfg := &config.Config{}
			cfg.Antigravity.AICodeEndpointMode = mode
			svc := &Service{cfg: cfg, coreManager: manager}

			cred := antigravityTestAuth("ccpa-only-switch-"+mode, ccpaASrv.URL)
			cred.Metadata["refresh_token"] = "refresh-ccpa-only-switch-" + mode
			if mode == "v1alpha" {
				cred.Attributes = map[string]string{
					"base_urls": aicodeGWSrv.URL + "," + ccpaASrv.URL,
				}
			}
			authA, errReg := manager.Register(t.Context(), cred)
			if errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(authA.ID) })

			// Phase 1: Publish the selected protocol's catalog into GlobalModelRegistry.
			svc.registerModelsForAuth(t.Context(), authA)
			svc.WaitAntigravityProbes()
			if !GlobalModelRegistry().ClientSupportsModel(authA.ID, "gemini-3-flash") {
				t.Fatal("Phase 1 did not register CCPA-A model gemini-3-flash")
			}

			// Phase 2: Switch ONLY CCPA endpoint to CCPA-B while AICode routeFingerprint stays unchanged,
			// and the selected protocol returns 503.
			failAICode.Store(true)
			latestA, _ := manager.GetByID(authA.ID)
			updatedB := latestA.Clone()
			if mode == "v1alpha" {
				updatedB.Attributes["base_urls"] = aicodeGWSrv.URL + "," + ccpaBSrv.URL
			} else {
				updatedB.Attributes["base_url"] = ccpaBSrv.URL
			}
			authB, errUpdate := manager.Update(t.Context(), updatedB)
			if errUpdate != nil {
				t.Fatalf("Update() error = %v", errUpdate)
			}
			if svc.antigravitySnapshotRouteFingerprint(latestA) != svc.antigravitySnapshotRouteFingerprint(authB) {
				t.Fatal("expected AICode snapshotRouteFingerprint to remain unchanged on CCPA-only endpoint switch")
			}
			if svc.antigravityCapabilityKey(latestA) == svc.antigravityCapabilityKey(authB) {
				t.Fatal("expected capability cacheKey to change on CCPA-only endpoint switch")
			}

			svc.refreshAntigravityModels(t.Context())
			svc.WaitAntigravityProbes()

			wantLegacy := int32(0)
			if mode == "v1internal" {
				wantLegacy = 2
			}
			if got := legacyHits.Load(); got != wantLegacy {
				t.Fatalf("legacy hits = %d, want %d for mode %s", got, wantLegacy, mode)
			}
			if GlobalModelRegistry().ClientSupportsModel(authB.ID, "gemini-3-flash") {
				t.Fatal("GlobalModelRegistry still advertised CCPA-A-only model gemini-3-flash after CCPA-only switch failed all probes")
			}
		})
	}
}

func TestAntigravityStaleRouteRevocationRetriesAfterRegistryEpochMismatch(t *testing.T) {
	for _, scenario := range []string{
		"retry_within_backoff",
		"retry_after_backoff_still_failing",
		"retry_after_backoff_recovers_new_catalog",
	} {
		t.Run(scenario, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(func() {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
			})
			t.Setenv("USE_AICODE", "")
			t.Setenv("AICODE_ENDPOINT_URL", "")

			currentTime := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
			origNow := antigravityNowFunc
			antigravityNowFunc = func() time.Time { return currentTime }
			t.Cleanup(func() { antigravityNowFunc = origNow })

			var ccpaBRecover atomic.Bool
			var ccpaBHits atomic.Int32

			ccpaASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
			}))
			t.Cleanup(ccpaASrv.Close)

			ccpaBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ccpaBHits.Add(1)
				if !ccpaBRecover.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"models":{"gemini-3.1-flash-lite":{"model":"MODEL_PLACEHOLDER_M99"}}}`)
			}))
			t.Cleanup(ccpaBSrv.Close)

			manager := coreauth.NewManager(nil, nil, nil)
			cfg := &config.Config{}
			svc := &Service{cfg: cfg, coreManager: manager}

			cred := antigravityTestAuth("revoke-retry-"+scenario, ccpaASrv.URL)
			cred.Metadata["refresh_token"] = "refresh-revoke-retry-" + scenario
			authA, errReg := manager.Register(t.Context(), cred)
			if errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(authA.ID) })

			// Phase 1: Publish CCPA-A catalog and capture the pre-race registry epoch.
			svc.registerModelsForAuth(t.Context(), authA)
			svc.WaitAntigravityProbes()
			if !GlobalModelRegistry().ClientSupportsModel(authA.ID, "gemini-3-flash") {
				t.Fatal("Phase 1 did not register CCPA-A model gemini-3-flash")
			}
			staleRegEpoch := GlobalModelRegistry().ClientRegistrationEpoch(authA.ID)

			// Phase 2: Switch to CCPA-B (503) and simulate a concurrent registry generation bump
			// so the first ReplaceClientModels(..., nil) call returns false.
			latestA, _ := manager.GetByID(authA.ID)
			updatedB := latestA.Clone()
			updatedB.Attributes["base_url"] = ccpaBSrv.URL
			authB, errUpdate := manager.Update(t.Context(), updatedB)
			if errUpdate != nil {
				t.Fatalf("Update() error = %v", errUpdate)
			}
			GlobalModelRegistry().RegisterClient(authB.ID, "antigravity", GlobalModelRegistry().GetModelsForClient(authB.ID))
			newRegEpoch := GlobalModelRegistry().ClientRegistrationEpoch(authB.ID)
			if newRegEpoch == staleRegEpoch {
				t.Fatal("RegisterClient did not advance registry epoch")
			}

			// First revocation attempt runs with staleRegEpoch -> ReplaceClientModels(..., nil) returns false.
			_, hints1 := svc.probeAndRegisterAntigravityModels(t.Context(), authB, "antigravity", authB.RegistrationEpoch, staleRegEpoch)
			if !hints1.staleRouteCleared {
				t.Fatal("first failed CCPA-B probe did not signal staleRouteCleared")
			}
			if !GlobalModelRegistry().ClientSupportsModel(authB.ID, "gemini-3-flash") {
				t.Fatal("expected stale model to remain registered after epoch-mismatched ReplaceClientModels returned false")
			}
			antigravityCapabilityMu.RLock()
			pubAfterMiss, hasPubAfterMiss := svc.antigravityPublishedSnapshots[authB.ID]
			antigravityCapabilityMu.RUnlock()
			if !hasPubAfterMiss || !pubAfterMiss.pendingRevoke {
				t.Fatalf("expected pendingRevoke retained in antigravityPublishedSnapshots after ReplaceClientModels failed, got (%+v, %v)", pubAfterMiss, hasPubAfterMiss)
			}

			// Phase 3: Subsequent refresh with matching registry generation retries revocation (or publishes new catalog).
			switch scenario {
			case "retry_within_backoff":
				// Retry immediately while failure backoff is active; must not hammer upstream or drop revocation.
				hitsBefore := ccpaBHits.Load()
				svc.refreshAntigravityModels(t.Context())
				svc.WaitAntigravityProbes()
				if ccpaBHits.Load() != hitsBefore {
					t.Fatalf("retry_within_backoff unexpectedly re-probed during backoff: hits %d -> %d", hitsBefore, ccpaBHits.Load())
				}
				if GlobalModelRegistry().ClientSupportsModel(authB.ID, "gemini-3-flash") {
					t.Fatal("retry_within_backoff did not revoke stale gemini-3-flash once registry epoch matched")
				}
				antigravityCapabilityMu.RLock()
				_, stillHasPub := svc.antigravityPublishedSnapshots[authB.ID]
				antigravityCapabilityMu.RUnlock()
				if stillHasPub {
					t.Fatal("pendingRevoke entry was not cleared after ReplaceClientModels(..., nil) succeeded")
				}
			case "retry_after_backoff_still_failing":
				currentTime = currentTime.Add(antigravityCapabilityRetryMax + time.Minute)
				svc.refreshAntigravityModels(t.Context())
				svc.WaitAntigravityProbes()
				if ccpaBHits.Load() != 2 {
					t.Fatalf("retry_after_backoff_still_failing probe count = %d, want 2", ccpaBHits.Load())
				}
				if GlobalModelRegistry().ClientSupportsModel(authB.ID, "gemini-3-flash") {
					t.Fatal("retry_after_backoff_still_failing did not revoke stale gemini-3-flash once registry epoch matched")
				}
				antigravityCapabilityMu.RLock()
				_, stillHasPub := svc.antigravityPublishedSnapshots[authB.ID]
				antigravityCapabilityMu.RUnlock()
				if stillHasPub {
					t.Fatal("pendingRevoke entry was not cleared after post-backoff revocation succeeded")
				}
			case "retry_after_backoff_recovers_new_catalog":
				ccpaBRecover.Store(true)
				currentTime = currentTime.Add(antigravityCapabilityRetryMax + time.Minute)
				svc.refreshAntigravityModels(t.Context())
				svc.WaitAntigravityProbes()
				if GlobalModelRegistry().ClientSupportsModel(authB.ID, "gemini-3-flash") {
					t.Fatal("stale gemini-3-flash remained after CCPA-B recovered with a fresh catalog")
				}
				if !GlobalModelRegistry().ClientSupportsModel(authB.ID, "gemini-3.1-flash-lite") {
					t.Fatal("recovered CCPA-B catalog gemini-3.1-flash-lite was not registered")
				}
				antigravityCapabilityMu.RLock()
				pubAfterRecover, hasPubAfterRecover := svc.antigravityPublishedSnapshots[authB.ID]
				antigravityCapabilityMu.RUnlock()
				if !hasPubAfterRecover || pubAfterRecover.pendingRevoke {
					t.Fatalf("expected clean published snapshot after CCPA-B recovery, got (%+v, %v)", pubAfterRecover, hasPubAfterRecover)
				}
			}
		})
	}
}

func TestAntigravitySwitchBackToBackoffRouteRevokesStaleModelsWithoutUpstreamRequest(t *testing.T) {
	for _, tc := range []struct {
		name              string
		mode              string
		simulateEpochRace bool
	}{
		{name: "v1internal_immediate", mode: "v1internal", simulateEpochRace: false},
		{name: "v1alpha_immediate", mode: "v1alpha", simulateEpochRace: false},
		{name: "v1internal_epoch_mismatch_retries_in_backoff", mode: "v1internal", simulateEpochRace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(func() {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
			})
			t.Setenv("USE_AICODE", "")
			t.Setenv("AICODE_ENDPOINT_URL", "")

			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Fatalf("ShutdownLocal() error = %v", errShutdown)
			}
			if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "backoff-revoke.db")); errConfigure != nil {
				t.Fatalf("ConfigureLocal() error = %v", errConfigure)
			}
			t.Cleanup(func() {
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Errorf("ShutdownLocal() cleanup error = %v", errShutdown)
				}
			})

			currentTime := time.Date(2026, 11, 29, 13, 0, 0, 0, time.UTC)
			origNow := antigravityNowFunc
			antigravityNowFunc = func() time.Time { return currentTime }
			t.Cleanup(func() { antigravityNowFunc = origNow })

			var routeBHits atomic.Int32
			var routeBAICodeHits atomic.Int32

			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"access_token":"aicode-backoff-revoke-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
			}))
			t.Cleanup(tokenSrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

			aicodeASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
					_, _ = fmt.Fprint(w, `{"licenses":[]}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-jetski-a"]}},"availableExperiences":[{"name":"exp-jetski-a","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}],"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
			}))
			t.Cleanup(aicodeASrv.Close)

			aicodeBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				routeBAICodeHits.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			t.Cleanup(aicodeBSrv.Close)

			ccpaASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.mode == "v1alpha" {
					routeBHits.Add(1)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
			}))
			t.Cleanup(ccpaASrv.Close)

			ccpaBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				routeBHits.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			t.Cleanup(ccpaBSrv.Close)

			manager := coreauth.NewManager(nil, nil, nil)
			cfg := &config.Config{}
			cfg.Antigravity.AICodeEndpointMode = tc.mode
			svc := &Service{cfg: cfg, coreManager: manager}

			cred := antigravityTestAuth("backoff-switch-"+tc.name, ccpaBSrv.URL)
			cred.Metadata["refresh_token"] = "refresh-backoff-switch-" + tc.name
			if tc.mode == "v1alpha" {
				t.Setenv("AICODE_ENDPOINT_URL", aicodeBSrv.URL)
				cred.Attributes = map[string]string{
					"base_urls": ccpaASrv.URL,
				}
			}
			authB1, errReg := manager.Register(t.Context(), cred)
			if errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(authB1.ID) })

			// Step 1: Route B fails and enters failure backoff (no prior published catalog).
			svc.registerModelsForAuth(t.Context(), authB1)
			svc.WaitAntigravityProbes()
			wantLegacy, wantAlpha := int32(1), int32(0)
			if tc.mode == "v1alpha" {
				wantLegacy, wantAlpha = 0, 1
			}
			if routeBHits.Load() != wantLegacy || routeBAICodeHits.Load() != wantAlpha {
				t.Fatalf("Step 1 Route B hits legacy/alpha = %d/%d, want %d/%d", routeBHits.Load(), routeBAICodeHits.Load(), wantLegacy, wantAlpha)
			}
			if GlobalModelRegistry().ClientSupportsModel(authB1.ID, "gemini-3-flash") {
				t.Fatal("Step 1 should not have registered Route A-only model gemini-3-flash")
			}

			// Step 2: Switch auth to Route A, which succeeds and registers Route A-only model.
			latestB1, _ := manager.GetByID(authB1.ID)
			authA := latestB1
			if tc.mode == "v1alpha" {
				t.Setenv("AICODE_ENDPOINT_URL", aicodeASrv.URL)
			} else {
				updatedA := latestB1.Clone()
				updatedA.Attributes["base_url"] = ccpaASrv.URL
				var errUpdateA error
				authA, errUpdateA = manager.Update(t.Context(), updatedA)
				if errUpdateA != nil {
					t.Fatalf("Update(Route A) error = %v", errUpdateA)
				}
			}
			svc.refreshAntigravityModels(t.Context())
			svc.WaitAntigravityProbes()
			if !GlobalModelRegistry().ClientSupportsModel(authA.ID, "gemini-3-flash") {
				t.Fatal("Step 2 did not register Route A-only model gemini-3-flash")
			}
			if tc.mode == "v1alpha" {
				if metaA, okMetaA := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), authA); !okMetaA || metaA.IsEmpty() {
					t.Fatalf("Step 2 did not persist Route A KV metadata: (%+v, %v)", metaA, okMetaA)
				}
			}

			// Step 3: Switch auth back to Route B while Route B is still in failure backoff.
			latestA, _ := manager.GetByID(authA.ID)
			authB2 := latestA
			if tc.mode == "v1alpha" {
				t.Setenv("AICODE_ENDPOINT_URL", aicodeBSrv.URL)
			} else {
				updatedB2 := latestA.Clone()
				updatedB2.Attributes["base_url"] = ccpaBSrv.URL
				var errUpdateB error
				authB2, errUpdateB = manager.Update(t.Context(), updatedB2)
				if errUpdateB != nil {
					t.Fatalf("Update(Route B) error = %v", errUpdateB)
				}
			}

			ccpaBHitsBefore := routeBHits.Load()
			aicodeBHitsBefore := routeBAICodeHits.Load()

			if tc.simulateEpochRace {
				// Simulate a concurrent registry epoch bump so the first local revocation
				// hits ReplaceClientModels(..., nil) == false and records pendingRevoke.
				staleRegEpoch := GlobalModelRegistry().ClientRegistrationEpoch(authB2.ID)
				GlobalModelRegistry().RegisterClient(authB2.ID, "antigravity", GlobalModelRegistry().GetModelsForClient(authB2.ID))
				_, hintsMiss := svc.probeAndRegisterAntigravityModels(t.Context(), authB2, "antigravity", authB2.RegistrationEpoch, staleRegEpoch)
				if !hintsMiss.staleRouteCleared {
					t.Fatal("expected local backoff revocation to signal staleRouteCleared")
				}
				if routeBHits.Load() != ccpaBHitsBefore || routeBAICodeHits.Load() != aicodeBHitsBefore {
					t.Fatalf("backoff revocation made upstream request during epoch race: ccpa %d->%d, aicode %d->%d",
						ccpaBHitsBefore, routeBHits.Load(), aicodeBHitsBefore, routeBAICodeHits.Load())
				}
				if !GlobalModelRegistry().ClientSupportsModel(authB2.ID, "gemini-3-flash") {
					t.Fatal("expected Route A model to remain until epoch matches")
				}
				antigravityCapabilityMu.RLock()
				pubMiss, hasPubMiss := svc.antigravityPublishedSnapshots[authB2.ID]
				antigravityCapabilityMu.RUnlock()
				if !hasPubMiss || !pubMiss.pendingRevoke {
					t.Fatalf("expected pendingRevoke tracked after ReplaceClientModels returned false, got (%+v, %v)", pubMiss, hasPubMiss)
				}
			}

			svc.refreshAntigravityModels(t.Context())
			svc.WaitAntigravityProbes()

			if routeBHits.Load() != ccpaBHitsBefore {
				t.Fatalf("switching back to Route B during backoff unexpectedly made v1internal upstream request: %d -> %d", ccpaBHitsBefore, routeBHits.Load())
			}
			if routeBAICodeHits.Load() != aicodeBHitsBefore {
				t.Fatalf("switching back to Route B during backoff unexpectedly made v1alpha upstream request: %d -> %d", aicodeBHitsBefore, routeBAICodeHits.Load())
			}
			if GlobalModelRegistry().ClientSupportsModel(authB2.ID, "gemini-3-flash") {
				t.Fatal("GlobalModelRegistry still advertised Route A-only model gemini-3-flash after switching back to backoff Route B")
			}
			antigravityCapabilityMu.RLock()
			_, stillTracked := svc.antigravityPublishedSnapshots[authB2.ID]
			antigravityCapabilityMu.RUnlock()
			if stillTracked {
				t.Fatal("expected antigravityPublishedSnapshots entry to be cleared after backoff revocation succeeded")
			}
			if tc.mode == "v1alpha" {
				if meta, okMeta := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), authB2); okMeta && !meta.IsEmpty() {
					t.Fatalf("expected Route A KV metadata to be cleared on backoff switch to Route B, got %+v", meta)
				}
			}
		})
	}
}

type rejectingAntigravityKVClient struct {
	kvstore.KVClient
	rejectWrites atomic.Bool
	setAttempts  atomic.Int32
}

func (r *rejectingAntigravityKVClient) KVSet(ctx context.Context, key string, raw []byte, opts kvstore.KVSetOptions) (bool, error) {
	r.setAttempts.Add(1)
	if r.rejectWrites.Load() {
		return false, errors.New("simulated kv snapshot rejection (oversized)")
	}
	return r.KVClient.KVSet(ctx, key, raw, opts)
}

func TestAntigravityRegisteredCatalogProvenanceDecoupledFromKVWriteFailure(t *testing.T) {
	t.Run("revokes_stale_route_models_when_prior_route_kv_write_failed", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "kv-reject.db"))
		if errOpen != nil {
			t.Fatalf("OpenBoltStore() error = %v", errOpen)
		}
		t.Cleanup(func() {
			if errClose := backend.Close(); errClose != nil {
				t.Errorf("BoltStore.Close() error = %v", errClose)
			}
		})
		rejectingKV := &rejectingAntigravityKVClient{KVClient: backend}
		rejectingKV.rejectWrites.Store(true)
		kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return rejectingKV, true, nil })
		t.Cleanup(func() { kvstore.RegisterHomeProvider(nil) })

		var failAICode atomic.Bool
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"aicode-kv-fail-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)
		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

		aicodeASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
				_, _ = fmt.Fprint(w, `{"licenses":[]}`)
				return
			}
			if failAICode.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-flash"]}},"availableExperiences":[{"name":"exp-flash","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}]}`)
		}))
		t.Cleanup(aicodeASrv.Close)

		aicodeBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(aicodeBSrv.Close)

		ccpaASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(ccpaASrv.Close)

		ccpaBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(ccpaBSrv.Close)

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "v1alpha"
		svc := &Service{cfg: cfg, coreManager: manager}

		cred := antigravityTestAuth("kv-reject-revoke", ccpaASrv.URL)
		cred.Metadata["refresh_token"] = "refresh-kv-reject-revoke"
		cred.Attributes = map[string]string{
			"base_urls": ccpaASrv.URL,
		}
		t.Setenv("AICODE_ENDPOINT_URL", aicodeASrv.URL)
		authA, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(authA.ID) })

		// Phase 1: Route A registers models in GlobalModelRegistry, but KV write is rejected.
		svc.registerModelsForAuth(t.Context(), authA)
		svc.WaitAntigravityProbes()
		if !GlobalModelRegistry().ClientSupportsModel(authA.ID, "gemini-3-flash") {
			t.Fatal("Phase 1 did not register Route A model gemini-3-flash")
		}
		if rejectingKV.setAttempts.Load() == 0 {
			t.Fatal("Phase 1 never attempted KV snapshot write")
		}
		if _, foundKV := coreauth.LookupAntigravityModelEnum(t.Context(), authA, "gemini-3-flash"); foundKV {
			t.Fatal("expected KV snapshot write to have been rejected")
		}
		antigravityCapabilityMu.RLock()
		pubA, hasPubA := svc.antigravityPublishedSnapshots[authA.ID]
		antigravityCapabilityMu.RUnlock()
		if !hasPubA || !pubA.registered || pubA.kvPublished {
			t.Fatalf("expected registered=true and kvPublished=false after KV rejection, got (%+v, %v)", pubA, hasPubA)
		}

		// Phase 2: Switch to Route B where the selected v1alpha probe fails.
		failAICode.Store(true)
		t.Setenv("AICODE_ENDPOINT_URL", aicodeBSrv.URL)
		latestA, _ := manager.GetByID(authA.ID)
		updatedB := latestA.Clone()
		updatedB.Attributes["base_urls"] = ccpaBSrv.URL
		authB, errUpdate := manager.Update(t.Context(), updatedB)
		if errUpdate != nil {
			t.Fatalf("Update(Route B) error = %v", errUpdate)
		}

		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()

		if GlobalModelRegistry().ClientSupportsModel(authB.ID, "gemini-3-flash") {
			t.Fatal("GlobalModelRegistry still advertised Route A-only model gemini-3-flash after switching to failing Route B despite Route A KV write rejection")
		}
	})

	t.Run("retries_kv_publish_after_earlier_kv_rejection_without_reprobing", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		currentTime := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return currentTime }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "kv-retry.db"))
		if errOpen != nil {
			t.Fatalf("OpenBoltStore() error = %v", errOpen)
		}
		t.Cleanup(func() {
			if errClose := backend.Close(); errClose != nil {
				t.Errorf("BoltStore.Close() error = %v", errClose)
			}
		})
		rejectingKV := &rejectingAntigravityKVClient{KVClient: backend}
		rejectingKV.rejectWrites.Store(true)
		kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return rejectingKV, true, nil })
		t.Cleanup(func() { kvstore.RegisterHomeProvider(nil) })

		var ccpaHits atomic.Int32
		ccpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ccpaHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(ccpaSrv.Close)

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		svc := &Service{cfg: cfg, coreManager: manager}

		cred := antigravityTestAuth("kv-reject-retry", ccpaSrv.URL)
		cred.Metadata["refresh_token"] = "refresh-kv-reject-retry"
		authA, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(authA.ID) })

		svc.registerModelsForAuth(t.Context(), authA)
		svc.WaitAntigravityProbes()
		if ccpaHits.Load() != 1 {
			t.Fatalf("initial probe hits = %d, want 1", ccpaHits.Load())
		}
		if _, foundKV := coreauth.LookupAntigravityModelEnum(t.Context(), authA, "gemini-3-flash"); foundKV {
			t.Fatal("expected initial KV write to fail")
		}

		// Allow KV writes and refresh: must retry KV publish without making another upstream probe.
		rejectingKV.rejectWrites.Store(false)
		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()

		if ccpaHits.Load() != 1 {
			t.Fatalf("KV publish retry unexpectedly re-probed upstream: hits = %d, want 1", ccpaHits.Load())
		}
		if gotEnum, foundKV := coreauth.LookupAntigravityModelEnum(t.Context(), authA, "gemini-3-flash"); !foundKV || gotEnum != "MODEL_PLACEHOLDER_M18" {
			t.Fatalf("retried KV lookup = (%q, %v), want (MODEL_PLACEHOLDER_M18, true)", gotEnum, foundKV)
		}
		antigravityCapabilityMu.RLock()
		pubAfter, hasPubAfter := svc.antigravityPublishedSnapshots[authA.ID]
		antigravityCapabilityMu.RUnlock()
		if !hasPubAfter || !pubAfter.registered || !pubAfter.kvPublished {
			t.Fatalf("expected registered=true and kvPublished=true after KV retry, got (%+v, %v)", pubAfter, hasPubAfter)
		}
	})
}

func TestAntigravityPendingRevokeReclaimedOnAuthUnregisterAndRemoval(t *testing.T) {
	t.Run("apply_core_auth_removal_reclaims_pending_revoke_and_preserves_other_active_auth", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)

		manager := coreauth.NewManager(nil, nil, nil)
		svc := &Service{cfg: &config.Config{}, coreManager: manager}

		removedCred := antigravityTestAuth("pending-revoke-removed", "https://route-b.example.com")
		removedAuth, errRegRemoved := manager.Register(t.Context(), removedCred)
		if errRegRemoved != nil {
			t.Fatalf("Register(removed) error = %v", errRegRemoved)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(removedAuth.ID) })

		activeCred := antigravityTestAuth("pending-revoke-active", "https://route-b.example.com")
		activeAuth, errRegActive := manager.Register(t.Context(), activeCred)
		if errRegActive != nil {
			t.Fatalf("Register(active) error = %v", errRegActive)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(activeAuth.ID) })

		antigravityCapabilityMu.Lock()
		svc.setAntigravityPublishedSnapshotLocked(removedAuth.ID, antigravityPublishedSnapshotRef{
			registered:                true,
			registeredCacheKey:        "key-route-a",
			registeredRegistration:    removedAuth.RegistrationEpoch,
			pendingRevoke:             true,
			pendingRevokeCacheKey:     "key-route-b",
			pendingRevokeRouteFP:      "fp-route-b",
			pendingRevokeRegistration: removedAuth.RegistrationEpoch,
		})
		svc.setAntigravityPublishedSnapshotLocked(activeAuth.ID, antigravityPublishedSnapshotRef{
			registered:                true,
			registeredCacheKey:        "key-route-a-active",
			registeredRegistration:    activeAuth.RegistrationEpoch,
			pendingRevoke:             true,
			pendingRevokeCacheKey:     "key-route-b-active",
			pendingRevokeRouteFP:      "fp-route-b-active",
			pendingRevokeRegistration: activeAuth.RegistrationEpoch,
		})
		antigravityCapabilityMu.Unlock()

		svc.applyCoreAuthRemoval(t.Context(), removedAuth.ID)

		antigravityCapabilityMu.RLock()
		_, removedStillExists := svc.antigravityPublishedSnapshots[removedAuth.ID]
		activePub, activeStillExists := svc.antigravityPublishedSnapshots[activeAuth.ID]
		antigravityCapabilityMu.RUnlock()
		if removedStillExists {
			t.Fatal("applyCoreAuthRemoval did not reclaim pendingRevoke entry from antigravityPublishedSnapshots")
		}
		if !activeStillExists || !activePub.pendingRevoke {
			t.Fatalf("expected active auth pendingRevoke entry to remain preserved, got (%+v, %v)", activePub, activeStillExists)
		}
	})

	t.Run("disabled_auth_fenced_unregister_reclaims_pending_revoke", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		svc := &Service{cfg: cfg, coreManager: manager}

		cred := antigravityTestAuth("pending-revoke-disabled", "https://route-b.example.com")
		registered, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(registered.ID) })

		antigravityCapabilityMu.Lock()
		svc.setAntigravityPublishedSnapshotLocked(registered.ID, antigravityPublishedSnapshotRef{
			kvPublished:               true,
			cacheKey:                  "key-route-a",
			registration:              registered.RegistrationEpoch,
			registered:                true,
			registeredCacheKey:        "key-route-a",
			registeredRegistration:    registered.RegistrationEpoch,
			pendingRevoke:             true,
			pendingRevokeCacheKey:     "key-route-b",
			pendingRevokeRouteFP:      "fp-route-b",
			pendingRevokeRegistration: registered.RegistrationEpoch,
		})
		antigravityCapabilityMu.Unlock()

		disabledUpdate := registered.Clone()
		disabledUpdate.Disabled = true
		disabledAuth, errUpdate := manager.Update(t.Context(), disabledUpdate)
		if errUpdate != nil {
			t.Fatalf("Update(disabled) error = %v", errUpdate)
		}

		if !svc.registerModelsForAuth(t.Context(), disabledAuth) {
			t.Fatal("registerModelsForAuth(disabled) unexpectedly fenced out")
		}

		antigravityCapabilityMu.RLock()
		_, stillExists := svc.antigravityPublishedSnapshots[disabledAuth.ID]
		antigravityCapabilityMu.RUnlock()
		if stillExists {
			t.Fatal("disabling auth did not reclaim pendingRevoke entry from antigravityPublishedSnapshots")
		}
	})

	t.Run("gc_sweep_reclaims_deleted_auth_pending_revoke_while_preserving_active_auth", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		ccpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(ccpaSrv.Close)

		manager := coreauth.NewManager(nil, nil, nil)
		svc := &Service{cfg: &config.Config{}, coreManager: manager}

		deletedAuth, errRegDel := manager.Register(t.Context(), antigravityTestAuth("gc-deleted-pending", ccpaSrv.URL))
		if errRegDel != nil {
			t.Fatalf("Register(deleted) error = %v", errRegDel)
		}
		activeAuth, errRegAct := manager.Register(t.Context(), antigravityTestAuth("gc-active-pending", ccpaSrv.URL))
		if errRegAct != nil {
			t.Fatalf("Register(active) error = %v", errRegAct)
		}
		probeAuth, errRegProbe := manager.Register(t.Context(), antigravityTestAuth("gc-trigger-probe", ccpaSrv.URL))
		if errRegProbe != nil {
			t.Fatalf("Register(probe) error = %v", errRegProbe)
		}
		t.Cleanup(func() {
			GlobalModelRegistry().UnregisterClient(deletedAuth.ID)
			GlobalModelRegistry().UnregisterClient(activeAuth.ID)
			GlobalModelRegistry().UnregisterClient(probeAuth.ID)
		})

		antigravityCapabilityMu.Lock()
		svc.setAntigravityPublishedSnapshotLocked(deletedAuth.ID, antigravityPublishedSnapshotRef{
			pendingRevoke:             true,
			pendingRevokeCacheKey:     "key-deleted-b",
			pendingRevokeRouteFP:      "fp-deleted-b",
			pendingRevokeRegistration: deletedAuth.RegistrationEpoch,
		})
		svc.setAntigravityPublishedSnapshotLocked(activeAuth.ID, antigravityPublishedSnapshotRef{
			pendingRevoke:             true,
			pendingRevokeCacheKey:     "key-active-b",
			pendingRevokeRouteFP:      "fp-active-b",
			pendingRevokeRegistration: activeAuth.RegistrationEpoch,
		})
		antigravityCapabilityMu.Unlock()

		// Simulate direct coreManager.Remove without going through applyCoreAuthRemoval.
		manager.Remove(t.Context(), deletedAuth.ID)

		// Trigger a probe on another auth so the GC sweep runs.
		svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), probeAuth)

		antigravityCapabilityMu.RLock()
		_, deletedStillExists := svc.antigravityPublishedSnapshots[deletedAuth.ID]
		activePub, activeStillExists := svc.antigravityPublishedSnapshots[activeAuth.ID]
		antigravityCapabilityMu.RUnlock()
		if deletedStillExists {
			t.Fatal("GC sweep did not reclaim pendingRevoke entry for deleted auth")
		}
		if !activeStillExists || !activePub.pendingRevoke {
			t.Fatalf("GC sweep dropped pendingRevoke entry for still-registered active auth: (%+v, %v)", activePub, activeStillExists)
		}
	})

	t.Run("stale_registration_epoch_cleanup_does_not_clobber_newer_epoch", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)

		const authID = "pending-revoke-epoch-guard"
		svc := &Service{cfg: &config.Config{}}
		antigravityCapabilityMu.Lock()
		svc.setAntigravityPublishedSnapshotLocked(authID, antigravityPublishedSnapshotRef{
			registered:                true,
			registeredCacheKey:        "key-epoch-2",
			registeredRegistration:    2,
			pendingRevoke:             true,
			pendingRevokeCacheKey:     "key-epoch-2-b",
			pendingRevokeRouteFP:      "fp-epoch-2-b",
			pendingRevokeRegistration: 2,
		})
		antigravityCapabilityMu.Unlock()

		// A delayed cleanup from registration epoch 1 must not delete epoch 2 state.
		svc.clearAntigravityPublishedSnapshotForAuth(authID, 1, true)

		antigravityCapabilityMu.RLock()
		pubAfterOld, existsAfterOld := svc.antigravityPublishedSnapshots[authID]
		antigravityCapabilityMu.RUnlock()
		if !existsAfterOld || !pubAfterOld.pendingRevoke || pubAfterOld.registeredRegistration != 2 {
			t.Fatalf("stale epoch 1 cleanup clobbered epoch 2 entry: (%+v, %v)", pubAfterOld, existsAfterOld)
		}

		// Cleanup matching epoch 2 reclaims the entry.
		svc.clearAntigravityPublishedSnapshotForAuth(authID, 2, true)
		antigravityCapabilityMu.RLock()
		_, existsAfterCur := svc.antigravityPublishedSnapshots[authID]
		antigravityCapabilityMu.RUnlock()
		if existsAfterCur {
			t.Fatal("epoch 2 cleanup did not reclaim entry")
		}
	})
}

func TestAntigravitySwitchBetweenProxyURLsInBackoffClearsRegistryAndKV(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	t.Setenv("USE_AICODE", "")

	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatalf("ShutdownLocal() error = %v", errShutdown)
	}
	if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "proxy-backoff-kv.db")); errConfigure != nil {
		t.Fatalf("ConfigureLocal() error = %v", errConfigure)
	}
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Errorf("ShutdownLocal() cleanup error = %v", errShutdown)
		}
	})

	currentTime := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
	origNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time { return currentTime }
	t.Cleanup(func() { antigravityNowFunc = origNow })

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("catalog probe bypassed the configured loopback proxy")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(origin.Close)
	t.Setenv("AICODE_ENDPOINT_URL", origin.URL)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = origin.URL + "/token"
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

	var proxyAHits atomic.Int32
	var proxyBHits atomic.Int32

	proxyASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyAHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "token"):
			_, _ = fmt.Fprint(w, `{"access_token":"aicode-proxy-a-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		case r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath:
			_, _ = fmt.Fprint(w, `{"licenses":[]}`)
		case r.URL.Path == sdkauth.AntigravityAICodeFetchConfigPath:
			_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-proxy-a"]}},"availableExperiences":[{"name":"exp-proxy-a","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}],"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
		default:
			t.Errorf("unexpected proxy request for %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(proxyASrv.Close)

	proxyBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyBHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(proxyBSrv.Close)

	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = "v1alpha"
	svc := &Service{cfg: cfg, coreManager: manager}

	cred := antigravityTestAuth("proxy-backoff-kv-clear", "http://127.0.0.1:1")
	cred.ProxyURL = proxyBSrv.URL
	cred.Metadata["refresh_token"] = "refresh-proxy-backoff-kv-clear"
	authB1, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(authB1.ID) })

	// Step 1: Route B (Proxy B) fails and enters failure backoff.
	svc.registerModelsForAuth(t.Context(), authB1)
	svc.WaitAntigravityProbes()
	if proxyBHits.Load() == 0 {
		t.Fatal("Step 1 expected probe attempts via Proxy B")
	}
	if GlobalModelRegistry().ClientSupportsModel(authB1.ID, "gemini-3-flash") {
		t.Fatal("Step 1 should not have registered Proxy A model")
	}

	// Step 2: Switch ONLY ProxyURL to Proxy A (identical snapshotRouteFingerprint, different cacheKey).
	latestB1, _ := manager.GetByID(authB1.ID)
	updatedA := latestB1.Clone()
	updatedA.ProxyURL = proxyASrv.URL
	authA, errUpdateA := manager.Update(t.Context(), updatedA)
	if errUpdateA != nil {
		t.Fatalf("Update(Proxy A) error = %v", errUpdateA)
	}
	if svc.antigravitySnapshotRouteFingerprint(authA) != svc.antigravitySnapshotRouteFingerprint(authB1) {
		t.Fatal("test setup precondition violated: Proxy A and Proxy B must share identical snapshotRouteFingerprint")
	}
	if svc.antigravityCapabilityKey(authA) == svc.antigravityCapabilityKey(authB1) {
		t.Fatal("test setup precondition violated: Proxy A and Proxy B must have distinct cacheKeys")
	}

	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	if proxyAHits.Load() == 0 {
		t.Fatal("Step 2 expected probe attempts via Proxy A")
	}
	if !GlobalModelRegistry().ClientSupportsModel(authA.ID, "gemini-3-flash") {
		t.Fatal("Step 2 did not register Proxy A model gemini-3-flash")
	}
	if gotEnum, okEnum := coreauth.LookupAntigravityModelEnum(t.Context(), authA, "gemini-3-flash"); !okEnum || gotEnum != "MODEL_PLACEHOLDER_M18" {
		t.Fatalf("Step 2 KV model enum = (%q, %v), want (MODEL_PLACEHOLDER_M18, true)", gotEnum, okEnum)
	}
	if metaA, okMetaA := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), authA); !okMetaA || metaA.IsEmpty() {
		t.Fatalf("Step 2 KV AICode snapshot = (%+v, %v), want populated", metaA, okMetaA)
	}

	// Step 3: Switch ONLY ProxyURL back to Proxy B while Proxy B is still in failure backoff.
	latestA, _ := manager.GetByID(authA.ID)
	updatedB2 := latestA.Clone()
	updatedB2.ProxyURL = proxyBSrv.URL
	authB2, errUpdateB := manager.Update(t.Context(), updatedB2)
	if errUpdateB != nil {
		t.Fatalf("Update(Proxy B) error = %v", errUpdateB)
	}

	proxyBHitsBefore := proxyBHits.Load()
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()

	if proxyBHits.Load() != proxyBHitsBefore {
		t.Fatalf("switching back to Proxy B in backoff unexpectedly made upstream HTTP requests: %d -> %d", proxyBHitsBefore, proxyBHits.Load())
	}
	if GlobalModelRegistry().ClientSupportsModel(authB2.ID, "gemini-3-flash") {
		t.Fatal("GlobalModelRegistry still advertised Proxy A model after switching back to backoff Proxy B")
	}
	if gotEnum, okEnum := coreauth.LookupAntigravityModelEnum(t.Context(), authB2, "gemini-3-flash"); okEnum {
		t.Fatalf("KV model enum snapshot leaked Proxy A enum %q after switching back to backoff Proxy B", gotEnum)
	}
	if metaB, okMetaB := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), authB2); okMetaB && !metaB.IsEmpty() {
		t.Fatalf("KV AICode snapshot leaked Proxy A metadata %+v after switching back to backoff Proxy B", metaB)
	}
	antigravityCapabilityMu.RLock()
	_, stillTracked := svc.antigravityPublishedSnapshots[authB2.ID]
	antigravityCapabilityMu.RUnlock()
	if stillTracked {
		t.Fatal("expected antigravityPublishedSnapshots entry to be cleared after proxy-switch backoff revocation")
	}
}

type failingDelAntigravityKVClient struct {
	kvstore.KVClient
	failDel     atomic.Bool
	delAttempts atomic.Int32
	failSet     atomic.Bool
	setAttempts atomic.Int32
}

func (f *failingDelAntigravityKVClient) KVDel(ctx context.Context, keys ...string) (int64, error) {
	f.delAttempts.Add(1)
	if f.failDel.Load() {
		return 0, errors.New("simulated transient kv delete failure")
	}
	return f.KVClient.KVDel(ctx, keys...)
}

func (f *failingDelAntigravityKVClient) KVSet(ctx context.Context, key string, value []byte, opts kvstore.KVSetOptions) (bool, error) {
	f.setAttempts.Add(1)
	if f.failSet.Load() {
		return false, errors.New("simulated transient kv set failure")
	}
	return f.KVClient.KVSet(ctx, key, value, opts)
}

func TestAntigravityPendingKVClearRetriesDuringBackoffAfterRegistryRevoke(t *testing.T) {
	for _, sameRouteFPProxySwitch := range []bool{false, true} {
		name := "different_route_fingerprint"
		if sameRouteFPProxySwitch {
			name = "same_route_fingerprint_proxy_switch"
		}
		t.Run(name, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(func() {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
			})
			t.Setenv("USE_AICODE", "")
			t.Setenv("AICODE_ENDPOINT_URL", "")

			backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "kv-del-retry.db"))
			if errOpen != nil {
				t.Fatalf("OpenBoltStore() error = %v", errOpen)
			}
			t.Cleanup(func() {
				if errClose := backend.Close(); errClose != nil {
					t.Errorf("BoltStore.Close() error = %v", errClose)
				}
			})
			flakyKV := &failingDelAntigravityKVClient{KVClient: backend}
			kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return flakyKV, true, nil })
			t.Cleanup(func() { kvstore.RegisterHomeProvider(nil) })

			currentTime := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
			origNow := antigravityNowFunc
			antigravityNowFunc = func() time.Time { return currentTime }
			t.Cleanup(func() { antigravityNowFunc = origNow })

			var routeBHits atomic.Int32
			var failSharedCCPA atomic.Bool

			origTokenEP := antigravityAICodeTokenEndpoint
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

			manager := coreauth.NewManager(nil, nil, nil)
			cfg := &config.Config{}
			cfg.Antigravity.AICodeEndpointMode = "v1alpha"
			svc := &Service{cfg: cfg, coreManager: manager}

			var authB1 *coreauth.Auth
			var switchToA func(*coreauth.Auth) *coreauth.Auth
			var switchToB func(*coreauth.Auth) *coreauth.Auth

			if sameRouteFPProxySwitch {
				origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					t.Error("catalog probe bypassed the configured loopback proxy")
					w.WriteHeader(http.StatusInternalServerError)
				}))
				t.Cleanup(origin.Close)
				t.Setenv("AICODE_ENDPOINT_URL", origin.URL)
				antigravityAICodeTokenEndpoint = origin.URL + "/token"
				proxyASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case strings.Contains(r.URL.Path, "token"):
						_, _ = fmt.Fprint(w, `{"access_token":"aicode-retry-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
					case r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath:
						_, _ = fmt.Fprint(w, `{"licenses":[]}`)
					case r.URL.Path == sdkauth.AntigravityAICodeFetchConfigPath:
						_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-proxy-retry"]}},"availableExperiences":[{"name":"exp-proxy-retry","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}],"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
					default:
						t.Errorf("unexpected proxy request for %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				t.Cleanup(proxyASrv.Close)
				proxyBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					routeBHits.Add(1)
					w.WriteHeader(http.StatusServiceUnavailable)
				}))
				t.Cleanup(proxyBSrv.Close)

				cred := antigravityTestAuth("kv-del-retry-"+name, "http://127.0.0.1:1")
				cred.ProxyURL = proxyBSrv.URL
				cred.Metadata["refresh_token"] = "refresh-kv-del-retry-" + name
				var errReg error
				authB1, errReg = manager.Register(t.Context(), cred)
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				switchToA = func(cur *coreauth.Auth) *coreauth.Auth {
					latest, _ := manager.GetByID(cur.ID)
					next := latest.Clone()
					next.ProxyURL = proxyASrv.URL
					updated, errUpd := manager.Update(t.Context(), next)
					if errUpd != nil {
						t.Fatalf("Update(Proxy A) error = %v", errUpd)
					}
					return updated
				}
				switchToB = func(cur *coreauth.Auth) *coreauth.Auth {
					latest, _ := manager.GetByID(cur.ID)
					next := latest.Clone()
					next.ProxyURL = proxyBSrv.URL
					updated, errUpd := manager.Update(t.Context(), next)
					if errUpd != nil {
						t.Fatalf("Update(Proxy B) error = %v", errUpd)
					}
					return updated
				}
			} else {
				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"access_token":"aicode-retry-fp-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
				}))
				t.Cleanup(tokenSrv.Close)
				antigravityAICodeTokenEndpoint = tokenSrv.URL

				aicodeASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-fp-retry"]}},"availableExperiences":[{"name":"exp-fp-retry","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}],"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
				}))
				t.Cleanup(aicodeASrv.Close)

				aicodeBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					routeBHits.Add(1)
					w.WriteHeader(http.StatusServiceUnavailable)
				}))
				t.Cleanup(aicodeBSrv.Close)

				ccpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if failSharedCCPA.Load() {
						routeBHits.Add(1)
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
				}))
				t.Cleanup(ccpaSrv.Close)

				failSharedCCPA.Store(true)
				t.Setenv("AICODE_ENDPOINT_URL", aicodeBSrv.URL)
				cred := antigravityTestAuth("kv-del-retry-"+name, ccpaSrv.URL)
				cred.Metadata["refresh_token"] = "refresh-kv-del-retry-" + name
				cred.Attributes = map[string]string{"base_urls": ccpaSrv.URL}
				var errReg error
				authB1, errReg = manager.Register(t.Context(), cred)
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				switchToA = func(cur *coreauth.Auth) *coreauth.Auth {
					failSharedCCPA.Store(false)
					t.Setenv("AICODE_ENDPOINT_URL", aicodeASrv.URL)
					latest, _ := manager.GetByID(cur.ID)
					return latest
				}
				switchToB = func(cur *coreauth.Auth) *coreauth.Auth {
					failSharedCCPA.Store(true)
					t.Setenv("AICODE_ENDPOINT_URL", aicodeBSrv.URL)
					latest, _ := manager.GetByID(cur.ID)
					return latest
				}
			}
			t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(authB1.ID) })

			// Step 1: Route B fails and enters failure backoff.
			svc.registerModelsForAuth(t.Context(), authB1)
			svc.WaitAntigravityProbes()
			if routeBHits.Load() == 0 {
				t.Fatal("Step 1 expected Route B probe attempts")
			}

			// Step 2: Switch to Route A -> registers model in registry and writes KV snapshot.
			authA := switchToA(authB1)
			svc.refreshAntigravityModels(t.Context())
			svc.WaitAntigravityProbes()
			if !GlobalModelRegistry().ClientSupportsModel(authA.ID, "gemini-3-flash") {
				t.Fatal("Step 2 did not register Route A model")
			}
			if gotEnum, okEnum := coreauth.LookupAntigravityModelEnum(t.Context(), authA, "gemini-3-flash"); !okEnum || gotEnum != "MODEL_PLACEHOLDER_M18" {
				t.Fatalf("Step 2 KV model enum = (%q, %v), want (MODEL_PLACEHOLDER_M18, true)", gotEnum, okEnum)
			}

			// Step 3: Inject KVDel failure, switch back to backoff Route B.
			// ReplaceClientModels(..., nil) succeeds, while KV delete fails -> pendingKVClear must stay tracked.
			flakyKV.failDel.Store(true)
			authB2 := switchToB(authA)
			hitsBeforeSwitch := routeBHits.Load()
			svc.refreshAntigravityModels(t.Context())
			svc.WaitAntigravityProbes()

			if routeBHits.Load() != hitsBeforeSwitch {
				t.Fatalf("Step 3 unexpectedly hit Route B during backoff: %d -> %d", hitsBeforeSwitch, routeBHits.Load())
			}
			if flakyKV.delAttempts.Load() == 0 {
				t.Fatal("Step 3 never attempted KVDel")
			}
			if GlobalModelRegistry().ClientSupportsModel(authB2.ID, "gemini-3-flash") {
				t.Fatal("Step 3 failed to revoke Route A model from GlobalModelRegistry")
			}
			if gotEnum, okEnum := coreauth.LookupAntigravityModelEnum(t.Context(), authB2, "gemini-3-flash"); !okEnum || gotEnum != "MODEL_PLACEHOLDER_M18" {
				t.Fatalf("Step 3 expected KV snapshot to still remain after simulated KVDel error: (%q, %v)", gotEnum, okEnum)
			}
			antigravityCapabilityMu.RLock()
			pubPending, hasPubPending := svc.antigravityPublishedSnapshots[authB2.ID]
			antigravityCapabilityMu.RUnlock()
			if !hasPubPending || !pubPending.pendingKVClear || pubPending.pendingRevoke || pubPending.registered {
				t.Fatalf("Step 3 expected pendingKVClear=true with registered=false and pendingRevoke=false, got (%+v, %v)", pubPending, hasPubPending)
			}

			// Step 4: Recover KV and refresh during backoff (clock unchanged).
			// Must retry and clear KV snapshot without making any upstream HTTP call, then drop tracking entry.
			flakyKV.failDel.Store(false)
			svc.refreshAntigravityModels(t.Context())
			svc.WaitAntigravityProbes()

			if routeBHits.Load() != hitsBeforeSwitch {
				t.Fatalf("Step 4 KV clear retry unexpectedly hit Route B during backoff: %d -> %d", hitsBeforeSwitch, routeBHits.Load())
			}
			if GlobalModelRegistry().ClientSupportsModel(authB2.ID, "gemini-3-flash") {
				t.Fatal("Step 4 GlobalModelRegistry unexpectedly re-advertised stale model")
			}
			if gotEnum, okEnum := coreauth.LookupAntigravityModelEnum(t.Context(), authB2, "gemini-3-flash"); okEnum {
				t.Fatalf("Step 4 KV retry did not clear stale model enum %q", gotEnum)
			}
			if metaAfter, okMetaAfter := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), authB2); okMetaAfter && !metaAfter.IsEmpty() {
				t.Fatalf("Step 4 KV retry did not clear stale AICode snapshot %+v", metaAfter)
			}
			antigravityCapabilityMu.RLock()
			_, stillTracked := svc.antigravityPublishedSnapshots[authB2.ID]
			antigravityCapabilityMu.RUnlock()
			if stillTracked {
				t.Fatal("Step 4 expected antigravityPublishedSnapshots entry to be removed once KV clear retry succeeded")
			}
		})
	}
}

func TestAntigravityPostUnregisterFencePreventsPendingRevokeResurrection(t *testing.T) {
	t.Run("unregistered_epoch_blocks_inflight_stale_clear_and_reregister_epoch_plus_one_succeeds", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatalf("ShutdownLocal() error = %v", errShutdown)
		}
		if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "fence-resurrection.db")); errConfigure != nil {
			t.Fatalf("ConfigureLocal() error = %v", errConfigure)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Errorf("ShutdownLocal() cleanup error = %v", errShutdown)
			}
		})

		// Simulate an auth registered at epoch E=2 with a stale KV snapshot from route A.
		const authID = "fence-resurrection-auth"
		authEpoch2 := antigravityTestAuth(authID, "https://route-b.example.com")
		authEpoch2.Metadata["refresh_token"] = "refresh-fence-resurrection"
		authEpoch2.RegistrationEpoch = 2
		authEpoch2.Generation = 1

		if !coreauth.StoreAntigravityModelCatalogFull(
			t.Context(),
			authEpoch2,
			map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
			nil,
			nil,
			nil,
			nil,
			&coreauth.AntigravityAICodeCatalogMetadata{
				UserTier:         "tier-old",
				FlagsLoaded:      true,
				RouteFingerprint: "fp-route-old-a",
			},
		) {
			t.Fatal("StoreAntigravityModelCatalogFull(route A) = false")
		}

		// Unregister at epoch E=2 (removes any snapshot tracking and installs removal fence at epoch 2).
		svcUnmanaged := &Service{cfg: &config.Config{}}
		svcUnmanaged.clearAntigravityPublishedSnapshotForAuth(authID, 2, true)

		// An in-flight clearStaleAntigravityRouteState at epoch <= 2 (entering lock after unregister)
		// must NOT resurrect pendingRevoke in antigravityPublishedSnapshots even though KV clear ran.
		retainedOld := antigravityModelCapabilityHints{}
		svcUnmanaged.clearStaleAntigravityRouteState(
			t.Context(),
			authEpoch2,
			"key-route-b-e2",
			"fp-route-new-b",
			&retainedOld,
			antigravityPublishedSnapshotStaleState{staleRegistry: true, staleKV: true},
			false,
		)
		if retainedOld.staleRouteCleared {
			t.Fatal("fenced in-flight stale clear at epoch E=2 unexpectedly set staleRouteCleared=true")
		}
		antigravityCapabilityMu.RLock()
		_, resurrectedE2 := svcUnmanaged.antigravityPublishedSnapshots[authID]
		antigravityCapabilityMu.RUnlock()
		if resurrectedE2 {
			t.Fatal("in-flight stale clear at epoch E=2 resurrected pendingRevoke entry after unregister")
		}

		// Also verify an even older epoch E-1=1 is fenced.
		authEpoch1 := authEpoch2.Clone()
		authEpoch1.RegistrationEpoch = 1
		retainedOlder := antigravityModelCapabilityHints{}
		svcUnmanaged.clearStaleAntigravityRouteState(
			t.Context(),
			authEpoch1,
			"key-route-b-e1",
			"fp-route-new-b",
			&retainedOlder,
			antigravityPublishedSnapshotStaleState{staleRegistry: true, staleKV: true},
			false,
		)
		antigravityCapabilityMu.RLock()
		_, resurrectedE1 := svcUnmanaged.antigravityPublishedSnapshots[authID]
		antigravityCapabilityMu.RUnlock()
		if resurrectedE1 {
			t.Fatal("in-flight stale clear at epoch E-1=1 resurrected pendingRevoke entry after unregister")
		}

		// Re-registration at epoch E+1=3 supersedes the removal fence and works normally.
		authEpoch3 := authEpoch2.Clone()
		authEpoch3.RegistrationEpoch = 3
		authEpoch3.Generation = 1
		if !coreauth.StoreAntigravityModelCatalogFull(
			t.Context(),
			authEpoch3,
			map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
			nil,
			nil,
			nil,
			nil,
			&coreauth.AntigravityAICodeCatalogMetadata{
				UserTier:         "tier-old",
				FlagsLoaded:      true,
				RouteFingerprint: "fp-route-old-a",
			},
		) {
			t.Fatal("StoreAntigravityModelCatalogFull(epoch 3 seed) = false")
		}
		retainedNew := antigravityModelCapabilityHints{}
		svcUnmanaged.clearStaleAntigravityRouteState(
			t.Context(),
			authEpoch3,
			"key-route-b-e3",
			"fp-route-new-b",
			&retainedNew,
			antigravityPublishedSnapshotStaleState{staleRegistry: true, staleKV: true},
			false,
		)
		if !retainedNew.staleRouteCleared {
			t.Fatal("re-registered epoch E+1=3 did not set staleRouteCleared=true")
		}
		antigravityCapabilityMu.RLock()
		pubE3, hasE3 := svcUnmanaged.antigravityPublishedSnapshots[authID]
		_, fenceStillExists := svcUnmanaged.antigravityRemovedEpochs[authID]
		antigravityCapabilityMu.RUnlock()
		if !hasE3 || !pubE3.pendingRevoke || pubE3.pendingRevokeRegistration != 3 {
			t.Fatalf("epoch E+1=3 expected active pendingRevoke entry, got (%+v, %v)", pubE3, hasE3)
		}
		if fenceStillExists {
			t.Fatal("expected obsolete epoch 2 removal fence to be pruned once epoch 3 registered")
		}
	})

	t.Run("managed_remove_reregister_and_disable_reenable_lifecycle", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		ccpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(ccpaSrv.Close)

		manager := coreauth.NewManager(nil, nil, nil)
		svc := &Service{cfg: &config.Config{}, coreManager: manager}

		cred := antigravityTestAuth("managed-fence-lifecycle", ccpaSrv.URL)
		auth1, errReg1 := manager.Register(t.Context(), cred)
		if errReg1 != nil {
			t.Fatalf("Register(1) error = %v", errReg1)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth1.ID) })

		svc.registerModelsForAuth(t.Context(), auth1)
		svc.WaitAntigravityProbes()
		if !GlobalModelRegistry().ClientSupportsModel(auth1.ID, "gemini-3-flash") {
			t.Fatal("initial registration at epoch 1 did not register model")
		}

		// Disable -> fences gen <= disabledGen, then re-enable on same RegistrationEpoch at newer Generation works.
		latest1, _ := manager.GetByID(auth1.ID)
		dis := latest1.Clone()
		dis.Disabled = true
		disabledAuth, errDis := manager.Update(t.Context(), dis)
		if errDis != nil {
			t.Fatalf("Update(disable) error = %v", errDis)
		}
		svc.registerModelsForAuth(t.Context(), disabledAuth)

		antigravityCapabilityMu.Lock()
		staleGenFenced := svc.antigravityRegistrationFencedLocked(auth1.ID, auth1.RegistrationEpoch, auth1.Generation)
		antigravityCapabilityMu.Unlock()
		if !staleGenFenced {
			t.Fatal("expected pre-disable Generation on disabled auth to be fenced")
		}

		ena := disabledAuth.Clone()
		ena.Disabled = false
		reenabledAuth, errEna := manager.Update(t.Context(), ena)
		if errEna != nil {
			t.Fatalf("Update(reenable) error = %v", errEna)
		}
		svc.registerModelsForAuth(t.Context(), reenabledAuth)
		svc.WaitAntigravityProbes()
		if !GlobalModelRegistry().ClientSupportsModel(reenabledAuth.ID, "gemini-3-flash") {
			t.Fatal("re-enabled auth at same RegistrationEpoch failed to register model")
		}
		antigravityCapabilityMu.RLock()
		pubReenabled, hasReenabled := svc.antigravityPublishedSnapshots[auth1.ID]
		antigravityCapabilityMu.RUnlock()
		if !hasReenabled || !pubReenabled.registered {
			t.Fatalf("re-enabled auth did not restore published snapshot provenance: (%+v, %v)", pubReenabled, hasReenabled)
		}

		// Remove at epoch E=1 -> fences epoch 1; re-register at epoch E+1=2 works normally.
		svc.applyCoreAuthRemoval(t.Context(), reenabledAuth.ID)
		antigravityCapabilityMu.Lock()
		removedEpochFenced := svc.antigravityRegistrationFencedLocked(auth1.ID, reenabledAuth.RegistrationEpoch, reenabledAuth.Generation+10)
		antigravityCapabilityMu.Unlock()
		if !removedEpochFenced {
			t.Fatal("expected removed auth epoch E=1 to remain fenced for all generations")
		}

		auth2, errReg2 := manager.Register(t.Context(), antigravityTestAuth("managed-fence-lifecycle", ccpaSrv.URL))
		if errReg2 != nil {
			t.Fatalf("Register(2) error = %v", errReg2)
		}
		if auth2.RegistrationEpoch <= reenabledAuth.RegistrationEpoch {
			t.Fatalf("expected re-registered epoch > %d, got %d", reenabledAuth.RegistrationEpoch, auth2.RegistrationEpoch)
		}
		svc.registerModelsForAuth(t.Context(), auth2)
		svc.WaitAntigravityProbes()
		if !GlobalModelRegistry().ClientSupportsModel(auth2.ID, "gemini-3-flash") {
			t.Fatal("re-registered auth at epoch E+1 failed to register model")
		}
		antigravityCapabilityMu.RLock()
		pub2, hasPub2 := svc.antigravityPublishedSnapshots[auth1.ID]
		_, hasFence2 := svc.antigravityRemovedEpochs[auth1.ID]
		antigravityCapabilityMu.RUnlock()
		if !hasPub2 || !pub2.registered || pub2.registeredRegistration != auth2.RegistrationEpoch {
			t.Fatalf("re-registered auth at epoch E+1 expected clean provenance, got (%+v, %v)", pub2, hasPub2)
		}
		if hasFence2 {
			t.Fatal("expected removal fence for epoch E to be cleared after epoch E+1 registered")
		}
	})
}

func TestAntigravityMultiManagerGCIsolation(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	ccpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
	}))
	t.Cleanup(ccpaSrv.Close)

	managerA := coreauth.NewManager(nil, nil, nil)
	managerB := coreauth.NewManager(nil, nil, nil)
	svcA := &Service{cfg: &config.Config{}, coreManager: managerA}
	svcB := &Service{cfg: &config.Config{}, coreManager: managerB}

	authAPending, errRegAP := managerA.Register(t.Context(), antigravityTestAuth("mgr-a-pending", ccpaSrv.URL))
	if errRegAP != nil {
		t.Fatalf("managerA.Register(pending) error = %v", errRegAP)
	}
	authARegistered, errRegAR := managerA.Register(t.Context(), antigravityTestAuth("mgr-a-registered", ccpaSrv.URL))
	if errRegAR != nil {
		t.Fatalf("managerA.Register(registered) error = %v", errRegAR)
	}
	authASharedID, errRegAS := managerA.Register(t.Context(), antigravityTestAuth("shared-auth-id", ccpaSrv.URL))
	if errRegAS != nil {
		t.Fatalf("managerA.Register(shared) error = %v", errRegAS)
	}
	authBDeleted, errRegBD := managerB.Register(t.Context(), antigravityTestAuth("shared-auth-id", ccpaSrv.URL))
	if errRegBD != nil {
		t.Fatalf("managerB.Register(shared) error = %v", errRegBD)
	}
	authBProbe, errRegBP := managerB.Register(t.Context(), antigravityTestAuth("mgr-b-probe", ccpaSrv.URL))
	if errRegBP != nil {
		t.Fatalf("managerB.Register(probe) error = %v", errRegBP)
	}
	t.Cleanup(func() {
		GlobalModelRegistry().UnregisterClient(authAPending.ID)
		GlobalModelRegistry().UnregisterClient(authARegistered.ID)
		GlobalModelRegistry().UnregisterClient(authASharedID.ID)
		GlobalModelRegistry().UnregisterClient(authBProbe.ID)
	})

	antigravityCapabilityMu.Lock()
	svcA.setAntigravityPublishedSnapshotLocked(authAPending.ID, antigravityPublishedSnapshotRef{
		registered:                 true,
		registeredCacheKey:         "key-mgr-a-old",
		registeredRegistration:     authAPending.RegistrationEpoch,
		pendingRevoke:              true,
		pendingRevokeCacheKey:      "key-mgr-a-b",
		pendingRevokeRouteFP:       "fp-mgr-a-b",
		pendingRevokeRegistration:  authAPending.RegistrationEpoch,
		pendingKVClear:             true,
		pendingKVClearForce:        true,
		pendingKVClearCacheKey:     "key-mgr-a-b",
		pendingKVClearRouteFP:      "fp-mgr-a-b",
		pendingKVClearRegistration: authAPending.RegistrationEpoch,
	})
	svcA.setAntigravityPublishedSnapshotLocked(authARegistered.ID, antigravityPublishedSnapshotRef{
		registered:             true,
		registeredCacheKey:     "key-mgr-a-evicted-cache-entry",
		registeredRegistration: authARegistered.RegistrationEpoch,
	})
	svcA.setAntigravityPublishedSnapshotLocked(authASharedID.ID, antigravityPublishedSnapshotRef{
		pendingRevoke:             true,
		pendingRevokeCacheKey:     "key-mgr-a-shared",
		pendingRevokeRouteFP:      "fp-mgr-a-shared",
		pendingRevokeRegistration: authASharedID.RegistrationEpoch,
	})
	svcB.setAntigravityPublishedSnapshotLocked(authBDeleted.ID, antigravityPublishedSnapshotRef{
		pendingRevoke:             true,
		pendingRevokeCacheKey:     "key-mgr-b-shared",
		pendingRevokeRouteFP:      "fp-mgr-b-shared",
		pendingRevokeRegistration: authBDeleted.RegistrationEpoch,
	})
	antigravityCapabilityMu.Unlock()

	// Remove Manager B's "shared-auth-id" (while Manager A's "shared-auth-id" remains active).
	managerB.Remove(t.Context(), authBDeleted.ID)

	// Run Manager B's GC sweep via a probe on Manager B.
	svcB.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), authBProbe)

	// Also verify direct defense-in-depth inside pruneStaleAntigravityPublishedSnapshots.
	svcB.pruneStaleAntigravityPublishedSnapshots([]antigravityPublishedSnapshotGCCandidate{
		{
			authID:                    authAPending.ID,
			pendingRevoke:             true,
			pendingRevokeRegistration: authAPending.RegistrationEpoch,
			pendingRevokeCacheKey:     "key-mgr-a-b",
			pendingRevokeRouteFP:      "fp-mgr-a-b",
		},
		{
			authID:                 authARegistered.ID,
			registered:             true,
			registeredRegistration: authARegistered.RegistrationEpoch,
			registeredCacheKey:     "key-mgr-a-evicted-cache-entry",
		},
	})

	antigravityCapabilityMu.RLock()
	pubAPending, hasAPending := svcA.antigravityPublishedSnapshots[authAPending.ID]
	pubARegistered, hasARegistered := svcA.antigravityPublishedSnapshots[authARegistered.ID]
	pubAShared, hasAShared := svcA.antigravityPublishedSnapshots[authASharedID.ID]
	_, hasBDeleted := svcB.antigravityPublishedSnapshots[authBDeleted.ID]
	antigravityCapabilityMu.RUnlock()

	if hasBDeleted {
		t.Fatal("Manager B GC sweep did not reclaim Manager B's own deleted auth entry")
	}
	if !hasAPending || !pubAPending.pendingRevoke || !pubAPending.pendingKVClear {
		t.Fatalf("Manager B GC sweep touched Manager A's pendingRevoke/pendingKVClear entry: (%+v, %v)", pubAPending, hasAPending)
	}
	if !hasARegistered || !pubARegistered.registered {
		t.Fatalf("Manager B GC sweep touched Manager A's registered entry: (%+v, %v)", pubARegistered, hasARegistered)
	}
	if !hasAShared || !pubAShared.pendingRevoke {
		t.Fatalf("Manager B GC sweep touched Manager A's entry sharing the same authID: (%+v, %v)", pubAShared, hasAShared)
	}
}

func TestAntigravityStaleClearAbortsWhenAuthSwitchedBackToProxyA(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "http://aicode-switchback-race.invalid")

	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	kvPath := filepath.Join(t.TempDir(), "switchback-race.db")
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Error(errShutdown)
		}
	})
	if errConfigure := kvstore.ConfigureLocal(true, kvPath); errConfigure != nil {
		t.Fatalf("ConfigureLocal() error = %v", errConfigure)
	}

	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = "v1alpha"
	svc := &Service{cfg: cfg, coreManager: manager}

	cred := antigravityTestAuth("ag-proxy-switchback-race", "http://ccpa-switchback.invalid")
	cred.ProxyURL = "http://proxy-a-race.invalid:8080"
	cred.Metadata["refresh_token"] = "refresh-proxy-switchback-race"
	authA1, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	routeFP := svc.antigravitySnapshotRouteFingerprint(authA1)
	cacheKeyA := svc.antigravityCapabilityKey(authA1)
	if !manager.StoreAntigravityModelCatalogFull(
		t.Context(),
		authA1,
		map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
		nil,
		nil,
		nil,
		nil,
		&coreauth.AntigravityAICodeCatalogMetadata{
			UserTier:         "tier-proxy-a",
			FlagsLoaded:      true,
			RouteFingerprint: routeFP,
		},
	) {
		t.Fatal("StoreAntigravityModelCatalogFull(A1) = false")
	}

	// Switch ONLY ProxyURL to Proxy B (Gen=2) so cacheKey differs while routeFP matches.
	nextB := authA1.Clone()
	nextB.ProxyURL = "http://proxy-b-race.invalid:8080"
	authB, errUpdB := manager.Update(t.Context(), nextB)
	if errUpdB != nil {
		t.Fatalf("Update(Proxy B) error = %v", errUpdB)
	}
	cacheKeyB := svc.antigravityCapabilityKey(authB)
	if cacheKeyB == cacheKeyA {
		t.Fatalf("expected different cacheKeys across proxies, both = %q", cacheKeyA)
	}
	if svc.antigravitySnapshotRouteFingerprint(authB) != routeFP {
		t.Fatalf("expected identical snapshotRouteFingerprint across proxy-only switch")
	}

	// Switch ProxyURL BACK to Proxy A (Gen=3) and record A's active published provenance.
	nextA2 := authB.Clone()
	nextA2.ProxyURL = "http://proxy-a-race.invalid:8080"
	authA2, errUpdA := manager.Update(t.Context(), nextA2)
	if errUpdA != nil {
		t.Fatalf("Update(Proxy A2) error = %v", errUpdA)
	}
	antigravityCapabilityMu.Lock()
	svc.setAntigravityPublishedSnapshotLocked(authA2.ID, antigravityPublishedSnapshotRef{
		kvPublished:                true,
		cacheKey:                   cacheKeyA,
		revision:                   1,
		routeFingerprint:           routeFP,
		registration:               authA2.RegistrationEpoch,
		generation:                 authA2.Generation,
		registered:                 true,
		registeredCacheKey:         cacheKeyA,
		registeredRouteFingerprint: routeFP,
		registeredRegistration:     authA2.RegistrationEpoch,
		registeredGeneration:       authA2.Generation,
	})
	antigravityCapabilityMu.Unlock()

	// Delayed Proxy B stale-clear now runs with authB (Gen=2, forceKVClear=true).
	retained := antigravityModelCapabilityHints{}
	staleStateB := antigravityPublishedSnapshotStaleState{
		staleRegistry: true,
		staleKV:       true,
		forceKVClear:  true,
	}
	svc.clearStaleAntigravityRouteState(t.Context(), authB, cacheKeyB, routeFP, &retained, staleStateB, false)

	if retained.staleRouteCleared {
		t.Fatal("delayed Proxy B stale-clear unexpectedly set retained.staleRouteCleared after switch back to Proxy A")
	}
	if gotEnum, okEnum := coreauth.LookupAntigravityModelEnum(t.Context(), authA2, "gemini-3-flash"); !okEnum || gotEnum != "MODEL_PLACEHOLDER_M18" {
		t.Fatalf("Proxy A KV snapshot was unexpectedly deleted by delayed Proxy B stale-clear: (%q, %v)", gotEnum, okEnum)
	}
	if meta, okMeta := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), authA2); !okMeta || meta.UserTier != "tier-proxy-a" {
		t.Fatalf("Proxy A AICode snapshot was unexpectedly deleted by delayed Proxy B stale-clear: (%+v, %v)", meta, okMeta)
	}
	antigravityCapabilityMu.RLock()
	pub, hasPub := svc.antigravityPublishedSnapshots[authA2.ID]
	antigravityCapabilityMu.RUnlock()
	if !hasPub || !pub.kvPublished || !pub.registered || pub.pendingRevoke || pub.pendingKVClear {
		t.Fatalf("Proxy A published snapshot provenance corrupted by delayed Proxy B stale-clear: (%+v, %v)", pub, hasPub)
	}
}

func TestAntigravityDisabledGenerationLowerBoundPersistsAfterReenable(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	kvPath := filepath.Join(t.TempDir(), "disable-fence-reenable.db")
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Error(errShutdown)
		}
	})
	if errConfigure := kvstore.ConfigureLocal(true, kvPath); errConfigure != nil {
		t.Fatalf("ConfigureLocal() error = %v", errConfigure)
	}

	var catalogHits atomic.Int32
	v1InternalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		catalogHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
	}))
	t.Cleanup(v1InternalSrv.Close)

	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = "v1internal"
	svc := &Service{cfg: cfg, coreManager: manager}

	// Step 1: Register auth at (Epoch=1, Gen=1).
	cred := antigravityTestAuth("ag-disable-lowerbound", v1InternalSrv.URL)
	cred.Metadata["refresh_token"] = "refresh-disable-lowerbound"
	authGen1, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(authGen1.ID) })
	if authGen1.RegistrationEpoch != 1 || authGen1.Generation != 1 {
		t.Fatalf("unexpected initial version: epoch=%d gen=%d", authGen1.RegistrationEpoch, authGen1.Generation)
	}
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	if !GlobalModelRegistry().ClientSupportsModel(authGen1.ID, "gemini-3-flash") {
		t.Fatal("Step 1 did not register gemini-3-flash")
	}

	// Step 2: Disable auth at (Epoch=1, Gen=2).
	disabledUpdate := authGen1.Clone()
	disabledUpdate.Disabled = true
	disabledUpdate.Status = coreauth.StatusDisabled
	authGen2, errDisable := manager.Update(t.Context(), disabledUpdate)
	if errDisable != nil {
		t.Fatalf("Update(disable) error = %v", errDisable)
	}
	if authGen2.RegistrationEpoch != 1 || authGen2.Generation != 2 {
		t.Fatalf("unexpected disabled version: epoch=%d gen=%d", authGen2.RegistrationEpoch, authGen2.Generation)
	}
	GlobalModelRegistry().UnregisterClient(authGen2.ID)
	svc.clearAntigravityPublishedSnapshotForDisabledAuth(authGen2.ID, authGen2.RegistrationEpoch, authGen2.Generation)

	// Step 3: Re-enable auth at (Epoch=1, Gen=3) and publish a fresh catalog + KV snapshot.
	reenabledUpdate := authGen2.Clone()
	reenabledUpdate.Disabled = false
	reenabledUpdate.Status = coreauth.StatusActive
	authGen3, errEnable := manager.Update(t.Context(), reenabledUpdate)
	if errEnable != nil {
		t.Fatalf("Update(re-enable) error = %v", errEnable)
	}
	if authGen3.RegistrationEpoch != 1 || authGen3.Generation != 3 {
		t.Fatalf("unexpected re-enabled version: epoch=%d gen=%d", authGen3.RegistrationEpoch, authGen3.Generation)
	}
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	if !GlobalModelRegistry().ClientSupportsModel(authGen3.ID, "gemini-3-flash") {
		t.Fatal("Step 3 did not re-register gemini-3-flash at (Epoch=1, Gen=3)")
	}

	antigravityCapabilityMu.RLock()
	fence, hasFence := svc.antigravityRemovedEpochs[authGen3.ID]
	pubBefore, hasPubBefore := svc.antigravityPublishedSnapshots[authGen3.ID]
	antigravityCapabilityMu.RUnlock()
	if !hasFence || fence.disabledEpoch != 1 || fence.disabledGeneration != 2 {
		t.Fatalf("expected disabled lower-bound fence (epoch=1, gen=2) to remain intact after re-enable publish, got (%+v, %v)", fence, hasFence)
	}
	if !hasPubBefore || !pubBefore.registered || pubBefore.registeredGeneration != 3 || !pubBefore.kvPublished || pubBefore.generation != 3 {
		t.Fatalf("expected published ref at Gen=3, got (%+v, %v)", pubBefore, hasPubBefore)
	}

	// Step 4: Delayed stale clear from pre-disable (Epoch=1, Gen=1) wakes up after Gen=3 published.
	// Exercise both the full clearStaleAntigravityRouteState path and direct fence checks (even if
	// published state were temporarily empty).
	staleRetained := antigravityModelCapabilityHints{}
	svc.clearStaleAntigravityRouteState(
		t.Context(),
		authGen1,
		"stale-pre-disable-cache-key",
		"stale-pre-disable-route-fp",
		&staleRetained,
		antigravityPublishedSnapshotStaleState{staleRegistry: true, staleKV: true, forceKVClear: true},
		false,
	)
	if staleRetained.staleRouteCleared {
		t.Fatal("delayed pre-disable (Epoch=1, Gen=1) stale clear unexpectedly set staleRouteCleared")
	}

	// A delayed disable cleanup for Gen=2 must also leave Gen=3's published state untouched.
	svc.clearAntigravityPublishedSnapshotForDisabledAuth(authGen2.ID, authGen2.RegistrationEpoch, authGen2.Generation)

	antigravityCapabilityMu.Lock()
	pubAfter, hasPubAfter := svc.antigravityPublishedSnapshots[authGen3.ID]
	fencedGen1 := svc.antigravityRegistrationFencedLocked(authGen3.ID, 1, 1)
	fencedGen2 := svc.antigravityRegistrationFencedLocked(authGen3.ID, 1, 2)
	fencedGen3 := svc.antigravityRegistrationFencedLocked(authGen3.ID, 1, 3)
	antigravityCapabilityMu.Unlock()

	if !hasPubAfter || !pubAfter.registered || !pubAfter.kvPublished || pubAfter.pendingRevoke || pubAfter.pendingKVClear {
		t.Fatalf("Gen=3 published state was clobbered by delayed Gen=1/Gen=2 tasks: (%+v, %v)", pubAfter, hasPubAfter)
	}
	if !fencedGen1 || !fencedGen2 || fencedGen3 {
		t.Fatalf("fence results (gen1=%v, gen2=%v, gen3=%v), want (true, true, false)", fencedGen1, fencedGen2, fencedGen3)
	}
	if !GlobalModelRegistry().ClientSupportsModel(authGen3.ID, "gemini-3-flash") {
		t.Fatal("GlobalModelRegistry lost Gen=3 model after delayed Gen=1 stale clear")
	}
	if gotEnum, okEnum := coreauth.LookupAntigravityModelEnum(t.Context(), authGen3, "gemini-3-flash"); !okEnum || gotEnum != "MODEL_PLACEHOLDER_M18" {
		t.Fatalf("KV snapshot lost Gen=3 enum after delayed Gen=1 stale clear: (%q, %v)", gotEnum, okEnum)
	}

	// Also verify the persisted lower-bound fence blocks (Epoch=1, Gen=1) even if pub is absent
	// (e.g. re-enable happened before Gen=3 published anything).
	antigravityCapabilityMu.Lock()
	delete(svc.antigravityPublishedSnapshots, authGen3.ID)
	fencedGen1WithoutPub := svc.antigravityRegistrationFencedLocked(authGen3.ID, 1, 1)
	fencedGen2WithoutPub := svc.antigravityRegistrationFencedLocked(authGen3.ID, 1, 2)
	fencedGen3WithoutPub := svc.antigravityRegistrationFencedLocked(authGen3.ID, 1, 3)
	antigravityCapabilityMu.Unlock()
	if !fencedGen1WithoutPub || !fencedGen2WithoutPub || fencedGen3WithoutPub {
		t.Fatalf("lower-bound fence without pub (gen1=%v, gen2=%v, gen3=%v), want (true, true, false)", fencedGen1WithoutPub, fencedGen2WithoutPub, fencedGen3WithoutPub)
	}
}

func TestAntigravityServiceShutdownReclaimsManagerSnapshotsAndFences(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})

	managerA := coreauth.NewManager(nil, nil, nil)
	managerB := coreauth.NewManager(nil, nil, nil)
	svcA := &Service{cfg: &config.Config{}, coreManager: managerA}
	svcB := &Service{cfg: &config.Config{}, coreManager: managerB}

	now := antigravityNowFunc()
	antigravityCapabilityMu.Lock()
	svcA.setAntigravityPublishedSnapshotLocked("auth-shared", antigravityPublishedSnapshotRef{
		registered:             true,
		registeredCacheKey:     "key-a-1",
		registeredRegistration: 1,
		pendingRevoke:          true,
		pendingKVClear:         true,
	})
	svcA.setAntigravityPublishedSnapshotLocked("auth-a-only", antigravityPublishedSnapshotRef{
		kvPublished:  true,
		cacheKey:     "key-a-2",
		registration: 2,
	})
	svcB.setAntigravityPublishedSnapshotLocked("auth-shared", antigravityPublishedSnapshotRef{
		registered:             true,
		registeredCacheKey:     "key-b-1",
		registeredRegistration: 1,
	})
	svcB.setAntigravityPublishedSnapshotLocked("auth-b-only", antigravityPublishedSnapshotRef{
		pendingRevoke:             true,
		pendingRevokeCacheKey:     "key-b-2",
		pendingRevokeRegistration: 1,
	})
	svcA.recordAntigravityRemovedEpochLocked("auth-shared", 1, now)
	svcA.recordAntigravityDisabledEpochLocked("auth-a-only", 2, 3, now)
	svcB.recordAntigravityRemovedEpochLocked("auth-shared", 1, now)
	antigravityCapabilityMu.Unlock()

	if errShutdown := svcA.Shutdown(t.Context()); errShutdown != nil {
		t.Fatalf("svcA.Shutdown() error = %v", errShutdown)
	}

	antigravityCapabilityMu.RLock()
	defer antigravityCapabilityMu.RUnlock()

	if !svcA.antigravitySnapshotsClosed {
		t.Fatal("expected svcA.antigravitySnapshotsClosed = true after Shutdown")
	}
	if len(svcA.antigravityPublishedSnapshots) != 0 || svcA.antigravityPublishedSnapshots != nil {
		t.Fatalf("svcA.antigravityPublishedSnapshots still contains entries after Shutdown: %+v", svcA.antigravityPublishedSnapshots)
	}
	if len(svcA.antigravityRemovedEpochs) != 0 || svcA.antigravityRemovedEpochs != nil {
		t.Fatalf("svcA.antigravityRemovedEpochs still contains entries after Shutdown: %+v", svcA.antigravityRemovedEpochs)
	}
	if _, ok := svcB.antigravityPublishedSnapshots["auth-shared"]; !ok {
		t.Fatal("svcA.Shutdown() unexpectedly removed svcB published snapshot auth-shared")
	}
	if _, ok := svcB.antigravityPublishedSnapshots["auth-b-only"]; !ok {
		t.Fatal("svcA.Shutdown() unexpectedly removed svcB published snapshot auth-b-only")
	}
	if _, ok := svcB.antigravityRemovedEpochs["auth-shared"]; !ok {
		t.Fatal("svcA.Shutdown() unexpectedly removed svcB fence auth-shared")
	}
}

type hookedAntigravityKVClient struct {
	kvstore.KVClient
	onGet       func(key string)
	onSet       func(key string)
	onDel       func(key string)
	delAttempts atomic.Int32
}

func (h *hookedAntigravityKVClient) KVGet(ctx context.Context, key string) ([]byte, bool, error) {
	if h.onGet != nil {
		h.onGet(key)
	}
	return h.KVClient.KVGet(ctx, key)
}

func (h *hookedAntigravityKVClient) KVSet(ctx context.Context, key string, raw []byte, opts kvstore.KVSetOptions) (bool, error) {
	written, errSet := h.KVClient.KVSet(ctx, key, raw, opts)
	if h.onSet != nil {
		h.onSet(key)
	}
	return written, errSet
}

func (h *hookedAntigravityKVClient) KVDel(ctx context.Context, keys ...string) (int64, error) {
	h.delAttempts.Add(1)
	if h.onDel != nil && len(keys) > 0 {
		h.onDel(keys[0])
	}
	return h.KVClient.KVDel(ctx, keys...)
}

func TestAntigravityGlobalConfigProxySwitchBackAtomicWithKVDelete(t *testing.T) {
	t.Run("concurrent_global_proxy_switch_back_aborts_stale_clear_and_preserves_kv", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "http://aicode-global-proxy-race.invalid")

		backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "global-proxy-switchback.db"))
		if errOpen != nil {
			t.Fatalf("OpenBoltStore() error = %v", errOpen)
		}
		t.Cleanup(func() {
			if errClose := backend.Close(); errClose != nil {
				t.Errorf("BoltStore.Close() error = %v", errClose)
			}
		})

		kvGetEntered := make(chan struct{})
		releaseKVGet := make(chan struct{})
		var hookOnce sync.Once
		var armKVGetHook atomic.Bool
		hookedKV := &hookedAntigravityKVClient{
			KVClient: backend,
			onGet: func(string) {
				if armKVGetHook.Load() {
					hookOnce.Do(func() {
						close(kvGetEntered)
						<-releaseKVGet
					})
				}
			},
		}
		kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return hookedKV, true, nil })
		t.Cleanup(func() { kvstore.RegisterHomeProvider(nil) })

		manager := coreauth.NewManager(nil, nil, nil)
		cfgA := &config.Config{}
		cfgA.ProxyURL = "http://global-proxy-a.invalid:8080"
		cfgA.Antigravity.AICodeEndpointMode = "v1alpha"
		svc := &Service{cfg: cfgA, coreManager: manager}

		// Auth has empty ProxyURL so it inherits global cfg.ProxyURL; its Generation never changes.
		cred := antigravityTestAuth("ag-global-proxy-atomic", "http://ccpa-global-proxy.invalid")
		cred.ProxyURL = ""
		cred.Metadata["refresh_token"] = "refresh-global-proxy-atomic"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		initialGen := auth.Generation
		routeFP := svc.antigravitySnapshotRouteFingerprint(auth)
		cacheKeyA := svc.antigravityCapabilityKey(auth)

		if !manager.StoreAntigravityModelCatalogFull(
			t.Context(),
			auth,
			map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
			nil,
			nil,
			nil,
			nil,
			&coreauth.AntigravityAICodeCatalogMetadata{
				UserTier:         "tier-global-proxy-a",
				FlagsLoaded:      true,
				RouteFingerprint: routeFP,
			},
		) {
			t.Fatal("StoreAntigravityModelCatalogFull(global Proxy A) = false")
		}

		// Switch global config ProxyURL from A -> B without mutating auth.
		cfgB := &config.Config{}
		cfgB.ProxyURL = "http://global-proxy-b.invalid:8080"
		cfgB.Antigravity.AICodeEndpointMode = "v1alpha"
		if commit := svc.commitConfigUpdate(cfgB); commit.cfg == nil {
			t.Fatal("commitConfigUpdate(cfgB) returned nil cfg")
		}
		cacheKeyB := svc.antigravityCapabilityKey(auth)
		if cacheKeyB == cacheKeyA {
			t.Fatalf("expected distinct cacheKeys for global Proxy A vs B, both = %q", cacheKeyA)
		}

		// Start B's stale clear while global config is Proxy B; pause it inside KVGet
		// (after pre-checks passed and while holding the per-key KV lock).
		armKVGetHook.Store(true)
		retained := antigravityModelCapabilityHints{}
		staleStateB := antigravityPublishedSnapshotStaleState{
			staleRegistry: true,
			staleKV:       true,
			forceKVClear:  true,
		}
		doneCh := make(chan struct{})
		go func() {
			defer close(doneCh)
			svc.clearStaleAntigravityRouteState(t.Context(), auth, cacheKeyB, routeFP, &retained, staleStateB, false)
		}()

		<-kvGetEntered

		// Switch global config ProxyURL BACK from B -> A while B is paused between KVGet and KVDel.
		cfgA2 := &config.Config{}
		cfgA2.ProxyURL = "http://global-proxy-a.invalid:8080"
		cfgA2.Antigravity.AICodeEndpointMode = "v1alpha"
		if commit := svc.commitConfigUpdate(cfgA2); commit.cfg == nil {
			t.Fatal("commitConfigUpdate(cfgA2) returned nil cfg")
		}
		latestAuth, exists := manager.GetByID(auth.ID)
		if !exists || latestAuth.Generation != initialGen {
			t.Fatalf("expected auth Generation unchanged (%d), got (%v, %d)", initialGen, exists, latestAuth.Generation)
		}
		antigravityCapabilityMu.Lock()
		svc.setAntigravityPublishedSnapshotLocked(auth.ID, antigravityPublishedSnapshotRef{
			kvPublished:                true,
			cacheKey:                   cacheKeyA,
			revision:                   1,
			routeFingerprint:           routeFP,
			registration:               auth.RegistrationEpoch,
			generation:                 auth.Generation,
			registered:                 true,
			registeredCacheKey:         cacheKeyA,
			registeredRouteFingerprint: routeFP,
			registeredRegistration:     auth.RegistrationEpoch,
			registeredGeneration:       auth.Generation,
		})
		antigravityCapabilityMu.Unlock()

		// Resume B's stale clear; guardDelete acquires cfgMu.RLock, observes Proxy A, and aborts before KVDel.
		close(releaseKVGet)
		<-doneCh

		if hookedKV.delAttempts.Load() != 0 {
			t.Fatalf("expected 0 KVDel calls after concurrent global ProxyURL switch back to A, got %d", hookedKV.delAttempts.Load())
		}
		if retained.staleRouteCleared {
			t.Fatal("stale clear unexpectedly set retained.staleRouteCleared after global ProxyURL switched back to A")
		}
		if gotEnum, okEnum := coreauth.LookupAntigravityModelEnum(t.Context(), auth, "gemini-3-flash"); !okEnum || gotEnum != "MODEL_PLACEHOLDER_M18" {
			t.Fatalf("Proxy A KV snapshot was deleted by delayed global-Proxy B stale clear: (%q, %v)", gotEnum, okEnum)
		}
		if meta, okMeta := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), auth); !okMeta || meta.UserTier != "tier-global-proxy-a" {
			t.Fatalf("Proxy A AICode snapshot was deleted by delayed global-Proxy B stale clear: (%+v, %v)", meta, okMeta)
		}
		antigravityCapabilityMu.RLock()
		pub, hasPub := svc.antigravityPublishedSnapshots[auth.ID]
		antigravityCapabilityMu.RUnlock()
		if !hasPub || !pub.kvPublished || !pub.registered || pub.pendingRevoke || pub.pendingKVClear {
			t.Fatalf("Proxy A published snapshot provenance corrupted: (%+v, %v)", pub, hasPub)
		}
	})

	t.Run("kv_delete_holds_cfgmu_rlock_blocking_concurrent_global_proxy_reload", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "http://aicode-global-proxy-lock.invalid")

		backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "global-proxy-lock.db"))
		if errOpen != nil {
			t.Fatalf("OpenBoltStore() error = %v", errOpen)
		}
		t.Cleanup(func() {
			if errClose := backend.Close(); errClose != nil {
				t.Errorf("BoltStore.Close() error = %v", errClose)
			}
		})

		manager := coreauth.NewManager(nil, nil, nil)
		cfgB := &config.Config{}
		cfgB.ProxyURL = "http://global-proxy-b-lock.invalid:8080"
		cfgB.Antigravity.AICodeEndpointMode = "v1alpha"
		svc := &Service{cfg: cfgB, coreManager: manager}

		kvDelEntered := make(chan struct{})
		releaseKVDel := make(chan struct{})
		var rlockHeldDuringKVDel atomic.Bool
		var delOnce sync.Once
		hookedKV := &hookedAntigravityKVClient{
			KVClient: backend,
			onDel: func(string) {
				if svc.cfgMu.TryLock() {
					svc.cfgMu.Unlock()
					rlockHeldDuringKVDel.Store(false)
				} else {
					rlockHeldDuringKVDel.Store(true)
				}
				delOnce.Do(func() {
					close(kvDelEntered)
					<-releaseKVDel
				})
			},
		}
		kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return hookedKV, true, nil })
		t.Cleanup(func() { kvstore.RegisterHomeProvider(nil) })

		cred := antigravityTestAuth("ag-global-proxy-rlock", "http://ccpa-global-proxy-lock.invalid")
		cred.ProxyURL = ""
		cred.Metadata["refresh_token"] = "refresh-global-proxy-rlock"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		routeFP := svc.antigravitySnapshotRouteFingerprint(auth)
		cacheKeyB := svc.antigravityCapabilityKey(auth)

		if !manager.StoreAntigravityModelCatalogFull(
			t.Context(),
			auth,
			map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
			nil,
			nil,
			nil,
			nil,
			&coreauth.AntigravityAICodeCatalogMetadata{
				UserTier:         "tier-global-proxy-a",
				FlagsLoaded:      true,
				RouteFingerprint: routeFP,
			},
		) {
			t.Fatal("StoreAntigravityModelCatalogFull() = false")
		}

		retained := antigravityModelCapabilityHints{}
		staleStateB := antigravityPublishedSnapshotStaleState{
			staleRegistry: true,
			staleKV:       true,
			forceKVClear:  true,
		}
		clearDone := make(chan struct{})
		go func() {
			defer close(clearDone)
			svc.clearStaleAntigravityRouteState(t.Context(), auth, cacheKeyB, routeFP, &retained, staleStateB, false)
		}()

		<-kvDelEntered
		if !rlockHeldDuringKVDel.Load() {
			close(releaseKVDel)
			<-clearDone
			t.Fatal("expected svc.cfgMu.RLock to be held continuously across KVDel")
		}

		// Launch a concurrent global config reload back to Proxy A; it must block on
		// svc.cfgMu.Lock until KVDel finishes and releases cfgMu.RLock.
		reloadDone := make(chan struct{})
		go func() {
			defer close(reloadDone)
			cfgA := &config.Config{}
			cfgA.ProxyURL = "http://global-proxy-a-lock.invalid:8080"
			cfgA.Antigravity.AICodeEndpointMode = "v1alpha"
			svc.commitConfigUpdate(cfgA)
		}()

		select {
		case <-reloadDone:
			close(releaseKVDel)
			<-clearDone
			t.Fatal("commitConfigUpdate(Proxy A) unexpectedly completed while KVDel was still in progress")
		default:
		}

		close(releaseKVDel)
		<-clearDone
		<-reloadDone

		if hookedKV.delAttempts.Load() != 1 {
			t.Fatalf("expected 1 KVDel attempt while Proxy B held cfgMu.RLock, got %d", hookedKV.delAttempts.Load())
		}
	})
}

func TestAntigravityGCCommitChecksGenerationForReenabledAuth(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})

	manager := coreauth.NewManager(nil, nil, nil)
	svc := &Service{cfg: &config.Config{}, coreManager: manager}

	const (
		sharedCacheKey = "same-route-cache-key"
		sharedRouteFP  = "same-route-fp"
	)

	// Step 1: Register auth at (Epoch=1, Gen=1) with pendingKVClear + pendingRevoke + registered + kvPublished.
	cred := antigravityTestAuth("ag-gc-generation-race", "http://ccpa-gc-gen.invalid")
	authGen1, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	if authGen1.RegistrationEpoch != 1 || authGen1.Generation != 1 {
		t.Fatalf("unexpected initial version: epoch=%d gen=%d", authGen1.RegistrationEpoch, authGen1.Generation)
	}

	// Step 2: Disable auth at (Epoch=1, Gen=2).
	dis := authGen1.Clone()
	dis.Disabled = true
	dis.Status = coreauth.StatusDisabled
	authGen2, errDis := manager.Update(t.Context(), dis)
	if errDis != nil {
		t.Fatalf("Update(disable) error = %v", errDis)
	}
	if authGen2.RegistrationEpoch != 1 || authGen2.Generation != 2 {
		t.Fatalf("unexpected disabled version: epoch=%d gen=%d", authGen2.RegistrationEpoch, authGen2.Generation)
	}

	// Step 3: GC collects stale candidate for disabled auth at (Epoch=1, Gen=1).
	gcCandidates := []antigravityPublishedSnapshotGCCandidate{
		{
			authID:                     authGen1.ID,
			generation:                 1,
			registeredGeneration:       1,
			pendingKVClear:             true,
			pendingKVClearRegistration: 1,
			pendingKVClearGeneration:   1,
			pendingKVClearCacheKey:     sharedCacheKey,
			pendingKVClearRouteFP:      sharedRouteFP,
			pendingRevoke:              true,
			pendingRevokeRegistration:  1,
			pendingRevokeGeneration:    1,
			pendingRevokeCacheKey:      sharedCacheKey,
			pendingRevokeRouteFP:       sharedRouteFP,
		},
	}
	stale := svc.filterStaleAntigravityPublishedSnapshots(gcCandidates)
	if len(stale) != 1 || !stale[0].pendingKVClear || !stale[0].pendingRevoke {
		t.Fatalf("filterStaleAntigravityPublishedSnapshots(disabled auth) = %+v, want 1 stale candidate", stale)
	}

	// Step 4: Before GC commits, auth re-enables at (Epoch=1, Gen=3) on the SAME epoch & route
	// and records a newer pendingKVClear (+ accompanying pendingRevoke/registered/kvPublished) at Gen=3.
	ena := authGen2.Clone()
	ena.Disabled = false
	ena.Status = coreauth.StatusActive
	authGen3, errEna := manager.Update(t.Context(), ena)
	if errEna != nil {
		t.Fatalf("Update(re-enable) error = %v", errEna)
	}
	if authGen3.RegistrationEpoch != 1 || authGen3.Generation != 3 {
		t.Fatalf("unexpected re-enabled version: epoch=%d gen=%d", authGen3.RegistrationEpoch, authGen3.Generation)
	}

	antigravityCapabilityMu.Lock()
	svc.setAntigravityPublishedSnapshotLocked(authGen3.ID, antigravityPublishedSnapshotRef{
		kvPublished:                true,
		cacheKey:                   sharedCacheKey,
		routeFingerprint:           sharedRouteFP,
		registration:               1,
		generation:                 3,
		registered:                 true,
		registeredCacheKey:         sharedCacheKey,
		registeredRouteFingerprint: sharedRouteFP,
		registeredRegistration:     1,
		registeredGeneration:       3,
		pendingKVClear:             true,
		pendingKVClearForce:        true,
		pendingKVClearCacheKey:     sharedCacheKey,
		pendingKVClearRouteFP:      sharedRouteFP,
		pendingKVClearRegistration: 1,
		pendingKVClearGeneration:   3,
		pendingRevoke:              true,
		pendingRevokeCacheKey:      sharedCacheKey,
		pendingRevokeRouteFP:       sharedRouteFP,
		pendingRevokeRegistration:  1,
		pendingRevokeGeneration:    3,
	})
	antigravityCapabilityMu.Unlock()

	// Step 5: GC commit runs for the stale (Epoch=1, Gen=1) candidate; it MUST NOT delete (Epoch=1, Gen=3).
	svc.commitStaleAntigravityPublishedSnapshots(stale)

	antigravityCapabilityMu.RLock()
	pubGen3, hasGen3 := svc.antigravityPublishedSnapshots[authGen3.ID]
	antigravityCapabilityMu.RUnlock()
	if !hasGen3 || !pubGen3.pendingKVClear || pubGen3.pendingKVClearGeneration != 3 ||
		!pubGen3.pendingRevoke || pubGen3.pendingRevokeGeneration != 3 ||
		!pubGen3.registered || pubGen3.registeredGeneration != 3 ||
		!pubGen3.kvPublished || pubGen3.generation != 3 {
		t.Fatalf("GC commit from (Epoch=1, Gen=1) clobbered active (Epoch=1, Gen=3) entry: (%+v, %v)", pubGen3, hasGen3)
	}

	// Step 6: Also verify registered-only GC candidate checks registeredGeneration and generation.
	regCandidate := []antigravityPublishedSnapshotGCCandidate{
		{
			authID:                     authGen1.ID,
			generation:                 1,
			registered:                 true,
			registeredRegistration:     1,
			registeredGeneration:       1,
			registeredCacheKey:         sharedCacheKey,
			registeredRouteFingerprint: sharedRouteFP,
		},
	}
	svc.commitStaleAntigravityPublishedSnapshots(regCandidate)
	antigravityCapabilityMu.RLock()
	pubAfterRegGC, hasAfterRegGC := svc.antigravityPublishedSnapshots[authGen3.ID]
	antigravityCapabilityMu.RUnlock()
	if !hasAfterRegGC || !pubAfterRegGC.registered || pubAfterRegGC.registeredGeneration != 3 || !pubAfterRegGC.kvPublished || pubAfterRegGC.generation != 3 {
		t.Fatalf("registered GC commit from (Epoch=1, Gen=1) clobbered (Epoch=1, Gen=3): (%+v, %v)", pubAfterRegGC, hasAfterRegGC)
	}

	// Step 7: Control check — when the entry actually matches (Epoch=1, Gen=1), GC commit reclaims it.
	antigravityCapabilityMu.Lock()
	svc.setAntigravityPublishedSnapshotLocked(authGen1.ID, antigravityPublishedSnapshotRef{
		kvPublished:                true,
		cacheKey:                   sharedCacheKey,
		routeFingerprint:           sharedRouteFP,
		registration:               1,
		generation:                 1,
		registered:                 true,
		registeredCacheKey:         sharedCacheKey,
		registeredRouteFingerprint: sharedRouteFP,
		registeredRegistration:     1,
		registeredGeneration:       1,
		pendingKVClear:             true,
		pendingKVClearCacheKey:     sharedCacheKey,
		pendingKVClearRouteFP:      sharedRouteFP,
		pendingKVClearRegistration: 1,
		pendingKVClearGeneration:   1,
		pendingRevoke:              true,
		pendingRevokeCacheKey:      sharedCacheKey,
		pendingRevokeRouteFP:       sharedRouteFP,
		pendingRevokeRegistration:  1,
		pendingRevokeGeneration:    1,
	})
	antigravityCapabilityMu.Unlock()

	svc.commitStaleAntigravityPublishedSnapshots(stale)

	antigravityCapabilityMu.RLock()
	_, stillHasGen1 := svc.antigravityPublishedSnapshots[authGen1.ID]
	antigravityCapabilityMu.RUnlock()
	if stillHasGen1 {
		t.Fatal("GC commit failed to reclaim matching stale (Epoch=1, Gen=1) entry")
	}
}

func TestAntigravityPostShutdownInFlightCommitDoesNotRetainEntries(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "post-shutdown-commit.db"))
	if errOpen != nil {
		t.Fatalf("OpenBoltStore() error = %v", errOpen)
	}
	t.Cleanup(func() {
		if errClose := backend.Close(); errClose != nil {
			t.Errorf("BoltStore.Close() error = %v", errClose)
		}
	})

	manager := coreauth.NewManager(nil, nil, nil)
	svc := &Service{cfg: &config.Config{}, coreManager: manager}

	// Hook KVSet so that Shutdown completes AFTER the in-flight worker finishes its KV write
	// and BEFORE the worker acquires antigravityCapabilityMu to commit in-memory tracking.
	kvSetDone := make(chan struct{})
	allowPostSetCommit := make(chan struct{})
	var setOnce sync.Once
	hookedKV := &hookedAntigravityKVClient{
		KVClient: backend,
		onSet: func(string) {
			setOnce.Do(func() {
				close(kvSetDone)
				<-allowPostSetCommit
			})
		},
	}
	kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return hookedKV, true, nil })
	t.Cleanup(func() { kvstore.RegisterHomeProvider(nil) })

	cred := antigravityTestAuth("ag-post-shutdown-commit", "http://ccpa-post-shutdown.invalid")
	cred.Metadata["refresh_token"] = "refresh-post-shutdown-commit"
	auth, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	key := svc.antigravityCapabilityKey(auth)
	routeFP := svc.antigravitySnapshotRouteFingerprint(auth)
	const rev uint64 = 42

	antigravityCapabilityMu.Lock()
	antigravityCapabilityCache[key] = antigravityCapabilityCacheEntry{
		hints: antigravityModelCapabilityHints{
			ModelIDs: map[string]struct{}{"gemini-3-flash": {}},
			revision: rev,
		},
		snapshotEnums:            map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
		snapshotEnumGrant:        antigravityModelEnumGrant(auth),
		snapshotRouteFingerprint: routeFP,
		snapshotPublished:        false,
		checkSeededEnums:         true,
		lastUsed:                 antigravityNowFunc(),
		expiresAt:                antigravityNowFunc().Add(time.Hour),
	}
	antigravityCapabilityMu.Unlock()

	publishDone := make(chan struct{})
	go func() {
		defer close(publishDone)
		svc.publishAntigravityModelEnums(t.Context(), auth, key, rev)
	}()

	// Wait until the worker has completed KVSet, then run Shutdown before letting it commit.
	<-kvSetDone
	if errShutdown := svc.Shutdown(t.Context()); errShutdown != nil {
		close(allowPostSetCommit)
		<-publishDone
		t.Fatalf("svc.Shutdown() error = %v", errShutdown)
	}
	close(allowPostSetCommit)
	<-publishDone

	// Also exercise late post-Shutdown revoke, stale clear, seeded check, and cleanup paths.
	retained := antigravityModelCapabilityHints{}
	svc.clearStaleAntigravityRouteState(
		t.Context(),
		auth,
		key,
		"different-route-fp",
		&retained,
		antigravityPublishedSnapshotStaleState{staleRegistry: true, staleKV: true, forceKVClear: true},
		false,
	)
	svc.checkSeededAntigravityModelEnums(t.Context(), auth)
	svc.clearAntigravityPublishedSnapshotForAuth(auth.ID, auth.RegistrationEpoch, true)
	svc.clearAntigravityPublishedSnapshotForDisabledAuth(auth.ID, auth.RegistrationEpoch, auth.Generation)

	regEpoch := GlobalModelRegistry().ClientRegistrationEpoch(auth.ID)
	svc.applyAntigravityModelHints(
		t.Context(),
		auth,
		"antigravity",
		antigravityModelCapabilityHints{
			ModelIDs: map[string]struct{}{"gemini-3-flash": {}},
			revision: rev,
		},
		key,
		auth.RegistrationEpoch,
		regEpoch,
	)

	antigravityCapabilityMu.RLock()
	defer antigravityCapabilityMu.RUnlock()
	if !svc.antigravitySnapshotsClosed {
		t.Fatal("expected svc.antigravitySnapshotsClosed to remain true after Shutdown")
	}
	if len(svc.antigravityPublishedSnapshots) != 0 || svc.antigravityPublishedSnapshots != nil {
		t.Fatalf("post-Shutdown commits leaked entries into svc.antigravityPublishedSnapshots: %+v", svc.antigravityPublishedSnapshots)
	}
	if len(svc.antigravityRemovedEpochs) != 0 || svc.antigravityRemovedEpochs != nil {
		t.Fatalf("post-Shutdown cleanup leaked entries into svc.antigravityRemovedEpochs: %+v", svc.antigravityRemovedEpochs)
	}
}

func TestAntigravityClearStaleRouteConfigReloadAndAuthUpdateNoDeadlock(t *testing.T) {
	t.Run("deterministic_three_way_lock_order_no_deadlock", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "http://aicode-deadlock-check.invalid")

		backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "deadlock-check.db"))
		if errOpen != nil {
			t.Fatalf("OpenBoltStore() error = %v", errOpen)
		}
		t.Cleanup(func() {
			if errClose := backend.Close(); errClose != nil {
				t.Errorf("BoltStore.Close() error = %v", errClose)
			}
		})

		kvDelEntered := make(chan struct{})
		releaseKVDel := make(chan struct{})
		var delOnce sync.Once
		hookedKV := &hookedAntigravityKVClient{
			KVClient: backend,
			onDel: func(string) {
				delOnce.Do(func() {
					close(kvDelEntered)
					<-releaseKVDel
				})
			},
		}
		kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return hookedKV, true, nil })
		t.Cleanup(func() { kvstore.RegisterHomeProvider(nil) })

		manager := coreauth.NewManager(nil, nil, nil)
		cfgB := &config.Config{}
		cfgB.ProxyURL = "http://deadlock-proxy-b.invalid:8080"
		cfgB.Antigravity.AICodeEndpointMode = "v1alpha"
		svc := &Service{cfg: cfgB, coreManager: manager}

		cred1 := antigravityTestAuth("ag-deadlock-auth-1", "http://ccpa-deadlock-1.invalid")
		cred1.ProxyURL = ""
		cred1.Metadata["refresh_token"] = "refresh-deadlock-1"
		auth1, errReg1 := manager.Register(t.Context(), cred1)
		if errReg1 != nil {
			t.Fatalf("Register(auth1) error = %v", errReg1)
		}

		cred2 := antigravityTestAuth("ag-deadlock-auth-2", "http://ccpa-deadlock-2.invalid")
		cred2.ProxyURL = ""
		cred2.Metadata["refresh_token"] = "refresh-deadlock-2"
		auth2, errReg2 := manager.Register(t.Context(), cred2)
		if errReg2 != nil {
			t.Fatalf("Register(auth2) error = %v", errReg2)
		}

		routeFP1 := svc.antigravitySnapshotRouteFingerprint(auth1)
		cacheKey1B := svc.antigravityCapabilityKey(auth1)
		if !manager.StoreAntigravityModelCatalogFull(
			t.Context(),
			auth1,
			map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
			nil,
			nil,
			nil,
			nil,
			&coreauth.AntigravityAICodeCatalogMetadata{
				UserTier:         "tier-deadlock-a",
				FlagsLoaded:      true,
				RouteFingerprint: routeFP1,
			},
		) {
			t.Fatal("StoreAntigravityModelCatalogFull(auth1) = false")
		}

		// Step 1 (G3): Start clearStaleAntigravityRouteState for auth1 and pause inside
		// KVDel while guardDelete continuously holds svc.cfgMu.RLock().
		retained := antigravityModelCapabilityHints{}
		staleState := antigravityPublishedSnapshotStaleState{
			staleRegistry: true,
			staleKV:       true,
			forceKVClear:  true,
		}
		clearDone := make(chan struct{})
		go func() {
			defer close(clearDone)
			svc.clearStaleAntigravityRouteState(t.Context(), auth1, cacheKey1B, routeFP1, &retained, staleState, false)
		}()
		<-kvDelEntered

		// Step 2 (G1): Acquire manager.mu.Lock() via PersistMetadataEntry on auth2 and
		// pause inside its validate callback (which subsequently acquires svc.cfgMu.RLock(),
		// exercising the reverse mgr.mu -> cfgMu.RLock lock order).
		mgrWriteLockHeld := make(chan struct{})
		releaseMgrWriteLock := make(chan struct{})
		var validateCalls atomic.Int32
		persistDone := make(chan struct{})
		go func() {
			defer close(persistDone)
			manager.PersistMetadataEntry(t.Context(), auth2.ID, auth2.RegistrationEpoch, "test_lock_order_probe", "v1", func(existing *coreauth.Auth) bool {
				// Call 1 runs under m.mu.RLock(); call 2 runs under m.mu.Lock().
				if validateCalls.Add(1) == 2 {
					close(mgrWriteLockHeld)
					<-releaseMgrWriteLock
					_ = svc.antigravityCapabilityKey(existing)
				}
				return true
			})
		}()
		<-mgrWriteLockHeld

		// Step 3 (G2): Launch a concurrent global config reload waiting on svc.cfgMu.Lock().
		// Wait deterministically until G2 enters the RWMutex write-waiter queue (TryRLock == false).
		reloadDone := make(chan struct{})
		go func() {
			defer close(reloadDone)
			cfgA := &config.Config{}
			cfgA.ProxyURL = "http://deadlock-proxy-a.invalid:8080"
			cfgA.Antigravity.AICodeEndpointMode = "v1alpha"
			svc.commitConfigUpdate(cfgA)
		}()
		for svc.cfgMu.TryRLock() {
			svc.cfgMu.RUnlock()
			runtime.Gosched()
		}

		// Step 4: Resume G3's KVDel while G1 STILL holds manager.mu.Lock().
		// If deleteFn acquired manager.mu while holding svc.cfgMu.RLock(), G3 would block on G1,
		// G2 would stay blocked on G3, and reloadDone would never complete.
		close(releaseKVDel)
		select {
		case <-reloadDone:
		case <-time.After(5 * time.Second):
			close(releaseMgrWriteLock)
			t.Fatal("deadlock detected: commitConfigUpdate blocked while KVDel waited on manager.mu under cfgMu.RLock")
		}

		// Step 5: While G1 still holds manager.mu.Lock() (and G3 may be waiting on mgr.GetByID in
		// the post-clear section of clearStaleAntigravityRouteState), another config update taking
		// svc.cfgMu.Lock() must succeed immediately without deadlocking on G3.
		secondReloadDone := make(chan struct{})
		go func() {
			defer close(secondReloadDone)
			cfgC := &config.Config{}
			cfgC.ProxyURL = "http://deadlock-proxy-c.invalid:8080"
			cfgC.Antigravity.AICodeEndpointMode = "v1alpha"
			svc.commitConfigUpdate(cfgC)
		}()
		select {
		case <-secondReloadDone:
		case <-time.After(5 * time.Second):
			close(releaseMgrWriteLock)
			t.Fatal("deadlock detected: post-clear GetByID held svc.cfgMu.RLock while waiting for manager.mu")
		}

		// Step 6: Release G1 so it completes PersistMetadataEntry (acquiring svc.cfgMu.RLock under
		// manager.mu.Lock) and unblocks G3's post-clear GetByID.
		close(releaseMgrWriteLock)
		for _, ch := range []chan struct{}{persistDone, clearDone} {
			select {
			case <-ch:
			case <-time.After(5 * time.Second):
				t.Fatal("deadlock detected waiting for PersistMetadataEntry / clearStaleAntigravityRouteState completion")
			}
		}
	})

	t.Run("concurrent_stress_clear_reload_update_and_persist", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "http://aicode-deadlock-stress.invalid")

		backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "deadlock-stress.db"))
		if errOpen != nil {
			t.Fatalf("OpenBoltStore() error = %v", errOpen)
		}
		t.Cleanup(func() {
			if errClose := backend.Close(); errClose != nil {
				t.Errorf("BoltStore.Close() error = %v", errClose)
			}
		})
		kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return backend, true, nil })
		t.Cleanup(func() { kvstore.RegisterHomeProvider(nil) })

		manager := coreauth.NewManager(nil, nil, nil)
		cfgInit := &config.Config{}
		cfgInit.ProxyURL = "http://stress-proxy-a.invalid:8080"
		cfgInit.Antigravity.AICodeEndpointMode = "v1alpha"
		svc := &Service{cfg: cfgInit, coreManager: manager}

		cred1 := antigravityTestAuth("ag-stress-auth-1", "http://ccpa-stress-1.invalid")
		cred1.ProxyURL = ""
		cred1.Metadata["refresh_token"] = "refresh-stress-1"
		auth1, errReg1 := manager.Register(t.Context(), cred1)
		if errReg1 != nil {
			t.Fatalf("Register(auth1) error = %v", errReg1)
		}
		cred2 := antigravityTestAuth("ag-stress-auth-2", "http://ccpa-stress-2.invalid")
		cred2.ProxyURL = ""
		cred2.Metadata["refresh_token"] = "refresh-stress-2"
		auth2, errReg2 := manager.Register(t.Context(), cred2)
		if errReg2 != nil {
			t.Fatalf("Register(auth2) error = %v", errReg2)
		}

		const iterations = 60
		done := make(chan struct{})
		go func() {
			defer close(done)
			var wg sync.WaitGroup
			wg.Add(4)

			// Worker 1: repeatedly seed and clear stale route state on auth1.
			go func() {
				defer wg.Done()
				for i := 0; i < iterations; i++ {
					routeFP := svc.antigravitySnapshotRouteFingerprint(auth1)
					cacheKey := svc.antigravityCapabilityKey(auth1)
					if i%2 == 0 {
						manager.StoreAntigravityModelCatalogFull(
							t.Context(),
							auth1,
							map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
							nil,
							nil,
							nil,
							nil,
							&coreauth.AntigravityAICodeCatalogMetadata{
								UserTier:         "tier-stress",
								FlagsLoaded:      true,
								RouteFingerprint: routeFP,
							},
						)
					}
					retained := antigravityModelCapabilityHints{}
					svc.clearStaleAntigravityRouteState(
						t.Context(),
						auth1,
						cacheKey,
						routeFP,
						&retained,
						antigravityPublishedSnapshotStaleState{
							staleRegistry: true,
							staleKV:       true,
							forceKVClear:  true,
						},
						false,
					)
				}
			}()

			// Worker 2: repeatedly hot-reload global ProxyURL (acquires cfgMu.Lock).
			go func() {
				defer wg.Done()
				for i := 0; i < iterations; i++ {
					cfgNext := &config.Config{}
					if i%2 == 0 {
						cfgNext.ProxyURL = "http://stress-proxy-b.invalid:8080"
					} else {
						cfgNext.ProxyURL = "http://stress-proxy-a.invalid:8080"
					}
					cfgNext.Antigravity.AICodeEndpointMode = "v1alpha"
					svc.commitConfigUpdate(cfgNext)
				}
			}()

			// Worker 3: repeatedly update auth2 (acquires mgr.mu.Lock).
			go func() {
				defer wg.Done()
				cur := auth2
				for i := 0; i < iterations; i++ {
					next := cur.Clone()
					if next.Metadata == nil {
						next.Metadata = make(map[string]any)
					}
					next.Metadata["stress_tick"] = i
					if updated, errUpd := manager.Update(t.Context(), next); errUpd == nil && updated != nil {
						cur = updated
					}
				}
			}()

			// Worker 4: repeatedly run PersistMetadataEntry with cfgMu.RLock inside validate
			// (exercises mgr.mu.Lock -> cfgMu.RLock concurrently with clearStaleAntigravityRouteState).
			go func() {
				defer wg.Done()
				for i := 0; i < iterations; i++ {
					manager.PersistMetadataEntry(t.Context(), auth2.ID, auth2.RegistrationEpoch, "stress_meta", i, func(existing *coreauth.Auth) bool {
						_ = svc.antigravityCapabilityKey(existing)
						return true
					})
				}
			}()

			wg.Wait()
		}()

		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatal("deadlock detected during concurrent ClearStaleRoute + commitConfigUpdate + manager.Update + PersistMetadataEntry stress test")
		}
	})
}

func TestAntigravityKVDeleteFollowedByGlobalProxySwitchBackClearsKVPublishedAndRepublishes(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "http://aicode-kv-resync.invalid")

	backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "kv-resync.db"))
	if errOpen != nil {
		t.Fatalf("OpenBoltStore() error = %v", errOpen)
	}
	t.Cleanup(func() {
		if errClose := backend.Close(); errClose != nil {
			t.Errorf("BoltStore.Close() error = %v", errClose)
		}
	})

	kvDelEntered := make(chan struct{})
	releaseKVDel := make(chan struct{})
	var delOnce sync.Once
	hookedKV := &hookedAntigravityKVClient{
		KVClient: backend,
		onDel: func(string) {
			delOnce.Do(func() {
				close(kvDelEntered)
				<-releaseKVDel
			})
		},
	}
	kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return hookedKV, true, nil })
	t.Cleanup(func() { kvstore.RegisterHomeProvider(nil) })

	manager := coreauth.NewManager(nil, nil, nil)
	cfgA := &config.Config{}
	cfgA.ProxyURL = "http://resync-proxy-a.invalid:8080"
	cfgA.Antigravity.AICodeEndpointMode = "v1alpha"
	svc := &Service{cfg: cfgA, coreManager: manager}

	cred := antigravityTestAuth("ag-kv-resync-switchback", "http://ccpa-kv-resync.invalid")
	cred.ProxyURL = ""
	cred.Metadata["refresh_token"] = "refresh-kv-resync-switchback"
	auth, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	routeFP := svc.antigravitySnapshotRouteFingerprint(auth)
	cacheKeyA := svc.antigravityCapabilityKey(auth)
	const revA uint64 = 42

	// Step 1: Proxy A publishes its KV snapshot and marks both cache entry and Service
	// provenance as published & registered for route A.
	if !manager.StoreAntigravityModelCatalogFull(
		t.Context(),
		auth,
		map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
		nil,
		nil,
		nil,
		nil,
		&coreauth.AntigravityAICodeCatalogMetadata{
			UserTier:         "tier-global-proxy-a",
			FlagsLoaded:      true,
			RouteFingerprint: routeFP,
		},
	) {
		t.Fatal("StoreAntigravityModelCatalogFull(Proxy A) = false")
	}
	entryA := antigravityCapabilityCacheEntry{
		hints: antigravityModelCapabilityHints{
			ModelIDs:         map[string]struct{}{"gemini-3-flash": {}},
			revision:         revA,
			routeFingerprint: routeFP,
		},
		snapshotEnums:            map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
		snapshotEnumGrant:        antigravityModelEnumGrant(auth),
		snapshotRouteFingerprint: routeFP,
		snapshotPublished:        true,
		snapshotAICodeMeta: &coreauth.AntigravityAICodeCatalogMetadata{
			UserTier:         "tier-global-proxy-a",
			FlagsLoaded:      true,
			RouteFingerprint: routeFP,
		},
		lastUsed:  antigravityNowFunc(),
		expiresAt: antigravityNowFunc().Add(time.Hour),
	}
	antigravityCapabilityMu.Lock()
	antigravityCapabilityCache[cacheKeyA] = entryA
	svc.setAntigravityPublishedSnapshotLocked(auth.ID, antigravityPublishedSnapshotRef{
		kvPublished:                true,
		cacheKey:                   cacheKeyA,
		revision:                   revA,
		routeFingerprint:           routeFP,
		grant:                      antigravityModelEnumGrant(auth),
		registration:               auth.RegistrationEpoch,
		generation:                 auth.Generation,
		registered:                 true,
		registeredCacheKey:         cacheKeyA,
		registeredRouteFingerprint: routeFP,
		registeredRegistration:     auth.RegistrationEpoch,
		registeredGeneration:       auth.Generation,
	})
	antigravityCapabilityMu.Unlock()

	// Step 2: Switch global config ProxyURL from A -> B.
	cfgB := &config.Config{}
	cfgB.ProxyURL = "http://resync-proxy-b.invalid:8080"
	cfgB.Antigravity.AICodeEndpointMode = "v1alpha"
	if commit := svc.commitConfigUpdate(cfgB); commit.cfg == nil {
		t.Fatal("commitConfigUpdate(cfgB) returned nil cfg")
	}
	cacheKeyB := svc.antigravityCapabilityKey(auth)
	if cacheKeyB == cacheKeyA {
		t.Fatalf("expected distinct cacheKeys for Proxy A vs B, both = %q", cacheKeyA)
	}

	// Step 3: Start Proxy B's stale clear and pause inside KVDel (holding svc.cfgMu.RLock).
	retained := antigravityModelCapabilityHints{}
	staleStateB := antigravityPublishedSnapshotStaleState{
		staleRegistry: true,
		staleKV:       true,
		forceKVClear:  true,
	}
	clearDone := make(chan struct{})
	go func() {
		defer close(clearDone)
		svc.clearStaleAntigravityRouteState(t.Context(), auth, cacheKeyB, routeFP, &retained, staleStateB, false)
	}()
	<-kvDelEntered

	// Step 4: Queue a global config reload switching ProxyURL BACK from B -> A while KVDel
	// holds svc.cfgMu.RLock(). Wait deterministically until commitConfigUpdate is queued as a
	// waiting writer on svc.cfgMu so Go's RWMutex hands it the lock immediately after guardDelete
	// releases svc.cfgMu.RLock(), before clearStaleAntigravityRouteState's post-clear check runs.
	reloadDone := make(chan struct{})
	go func() {
		defer close(reloadDone)
		cfgA2 := &config.Config{}
		cfgA2.ProxyURL = "http://resync-proxy-a.invalid:8080"
		cfgA2.Antigravity.AICodeEndpointMode = "v1alpha"
		svc.commitConfigUpdate(cfgA2)
	}()
	for svc.cfgMu.TryRLock() {
		svc.cfgMu.RUnlock()
		runtime.Gosched()
	}

	// Step 5: Let KVDel finish deleting the KV snapshot; cfgA2 immediately switches config
	// back to Proxy A, causing clearStaleAntigravityRouteState's post-clear check to return early.
	close(releaseKVDel)
	<-reloadDone
	<-clearDone

	if hookedKV.delAttempts.Load() != 1 {
		t.Fatalf("expected 1 KVDel call, got %d", hookedKV.delAttempts.Load())
	}
	if gotEnum, okEnum := coreauth.LookupAntigravityModelEnum(t.Context(), auth, "gemini-3-flash"); okEnum {
		t.Fatalf("expected KV snapshot to have been deleted by Proxy B, still got (%q, %v)", gotEnum, okEnum)
	}
	if retained.staleRouteCleared {
		t.Fatal("expected clearStaleAntigravityRouteState post-clear check to return early after switch back to Proxy A without revoking registry")
	}

	// Step 6: Verify kvPublished was cleared synchronously with the KV delete while Proxy A's
	// registry provenance remained intact, and that Proxy A now reports needsPublish == true.
	antigravityCapabilityMu.RLock()
	pubAfterDelete, hasPubAfterDelete := svc.antigravityPublishedSnapshotLocked(auth.ID)
	needsPublish := svc.antigravitySnapshotNeedsPublishLocked(auth, cacheKeyA, entryA, routeFP)
	antigravityCapabilityMu.RUnlock()

	if !hasPubAfterDelete {
		t.Fatal("expected Proxy A registry provenance entry to remain tracked")
	}
	if pubAfterDelete.kvPublished {
		t.Fatalf("expected kvPublished to be cleared after KVDel even when config switched B -> A immediately after delete, got %+v", pubAfterDelete)
	}
	if !pubAfterDelete.registered || pubAfterDelete.registeredCacheKey != cacheKeyA || pubAfterDelete.pendingRevoke {
		t.Fatalf("expected Proxy A registry provenance intact without pendingRevoke, got %+v", pubAfterDelete)
	}
	if !needsPublish {
		t.Fatal("expected antigravitySnapshotNeedsPublishLocked(Proxy A) == true after KV deletion")
	}

	// Step 7: Proxy A's next refresh republishes the deleted KV snapshot.
	svc.publishAntigravityModelEnums(t.Context(), auth, cacheKeyA, revA)

	if gotEnum, okEnum := coreauth.LookupAntigravityModelEnum(t.Context(), auth, "gemini-3-flash"); !okEnum || gotEnum != "MODEL_PLACEHOLDER_M18" {
		t.Fatalf("expected Proxy A refresh to republish KV model enum, got (%q, %v)", gotEnum, okEnum)
	}
	if meta, okMeta := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), auth); !okMeta || meta.UserTier != "tier-global-proxy-a" {
		t.Fatalf("expected Proxy A refresh to republish AICode metadata, got (%+v, %v)", meta, okMeta)
	}
	antigravityCapabilityMu.RLock()
	pubRepublished, hasPubRepublished := svc.antigravityPublishedSnapshotLocked(auth.ID)
	antigravityCapabilityMu.RUnlock()
	if !hasPubRepublished || !pubRepublished.kvPublished || pubRepublished.cacheKey != cacheKeyA || pubRepublished.revision != revA {
		t.Fatalf("expected Proxy A kvPublished provenance restored after republish, got (%+v, %v)", pubRepublished, hasPubRepublished)
	}
}

func TestAntigravityStaleLRUCleanupWithActiveKVPreservesKVPublished(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	t.Cleanup(func() {
		kvstore.RegisterHomeProvider(nil)
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Error(errShutdown)
		}
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "http://aicode-lru-vs-kv.invalid")

	manager := coreauth.NewManager(nil, nil, nil)
	cfgA := &config.Config{}
	cfgA.ProxyURL = "http://lru-vs-kv-proxy-a.invalid:8080"
	cfgA.Antigravity.AICodeEndpointMode = "v1alpha"
	svc := &Service{cfg: cfgA, coreManager: manager}

	cred := antigravityTestAuth("ag-lru-cleanup-active-kv", "http://ccpa-lru-vs-kv.invalid")
	cred.ProxyURL = ""
	cred.Metadata["refresh_token"] = "refresh-lru-vs-kv"
	auth, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	routeFPA := svc.antigravitySnapshotRouteFingerprint(auth)
	const routeFPB = "stale-lru-route-fp-b"
	if routeFPA == "" || routeFPA == routeFPB {
		t.Fatalf("unexpected routeFPA = %q", routeFPA)
	}
	cacheKeyA := svc.antigravityCapabilityKey(auth)

	// Step 1: With KV disabled (memory-only mode), seed a leftover Route B snapshot in the in-memory LRU.
	kvstore.RegisterHomeProvider(nil)
	if !manager.StoreAntigravityModelCatalogFull(
		t.Context(),
		auth,
		map[string]string{"gemini-3-flash": "MODEL_STALE_LRU_B"},
		nil,
		nil,
		nil,
		nil,
		&coreauth.AntigravityAICodeCatalogMetadata{
			UserTier:         "tier-stale-lru-b",
			FlagsLoaded:      true,
			RouteFingerprint: routeFPB,
		},
	) {
		t.Fatal("StoreAntigravityModelCatalogFull(memory LRU stale Route B) = false")
	}

	// Step 2: Activate BoltStore KV and publish a valid Route A snapshot to KV while the stale
	// Route B entry remains in the in-memory LRU.
	backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "lru-vs-kv.db"))
	if errOpen != nil {
		t.Fatalf("OpenBoltStore() error = %v", errOpen)
	}
	t.Cleanup(func() {
		if errClose := backend.Close(); errClose != nil {
			t.Errorf("BoltStore.Close() error = %v", errClose)
		}
	})
	hookedKV := &hookedAntigravityKVClient{KVClient: backend}
	kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return hookedKV, true, nil })

	if !manager.StoreAntigravityModelCatalogFull(
		t.Context(),
		auth,
		map[string]string{"gemini-3-flash": "MODEL_ACTIVE_KV_A"},
		nil,
		nil,
		nil,
		nil,
		&coreauth.AntigravityAICodeCatalogMetadata{
			UserTier:         "tier-active-kv-a",
			FlagsLoaded:      true,
			RouteFingerprint: routeFPA,
		},
	) {
		t.Fatal("StoreAntigravityModelCatalogFull(active KV Route A) = false")
	}

	antigravityCapabilityMu.Lock()
	svc.setAntigravityPublishedSnapshotLocked(auth.ID, antigravityPublishedSnapshotRef{
		kvPublished:                true,
		cacheKey:                   cacheKeyA,
		revision:                   7,
		routeFingerprint:           routeFPA,
		grant:                      antigravityModelEnumGrant(auth),
		registration:               auth.RegistrationEpoch,
		generation:                 auth.Generation,
		registered:                 true,
		registeredCacheKey:         cacheKeyA,
		registeredRouteFingerprint: routeFPA,
		registeredRegistration:     auth.RegistrationEpoch,
		registeredGeneration:       auth.Generation,
	})
	antigravityCapabilityMu.Unlock()

	// Step 3: Run stale-route cleanup for Route A (non-forced). KV holds valid Route A
	// (needKVDel == false) while LRU holds leftover Route B (needLRUDel == true).
	retained := antigravityModelCapabilityHints{}
	svc.clearStaleAntigravityRouteState(
		t.Context(),
		auth,
		cacheKeyA,
		routeFPA,
		&retained,
		antigravityPublishedSnapshotStaleState{},
		false,
	)

	// Active KV snapshot must remain untouched and kvPublished must stay true.
	if hookedKV.delAttempts.Load() != 0 {
		t.Fatalf("expected 0 KVDel calls for matching Route A KV snapshot, got %d", hookedKV.delAttempts.Load())
	}
	if gotEnum, okEnum := coreauth.LookupAntigravityModelEnum(t.Context(), auth, "gemini-3-flash"); !okEnum || gotEnum != "MODEL_ACTIVE_KV_A" {
		t.Fatalf("active KV Route A model enum was disturbed: (%q, %v)", gotEnum, okEnum)
	}
	if meta, okMeta := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), auth); !okMeta || meta.UserTier != "tier-active-kv-a" {
		t.Fatalf("active KV Route A AICode metadata was disturbed: (%+v, %v)", meta, okMeta)
	}

	antigravityCapabilityMu.RLock()
	pub, hasPub := svc.antigravityPublishedSnapshotLocked(auth.ID)
	antigravityCapabilityMu.RUnlock()
	if !hasPub || !pub.kvPublished || pub.cacheKey != cacheKeyA || pub.routeFingerprint != routeFPA {
		t.Fatalf("expected kvPublished to remain true for untouched active KV Route A snapshot, got (%+v, %v)", pub, hasPub)
	}
	if !pub.registered || pub.pendingRevoke || pub.pendingKVClear {
		t.Fatalf("unexpected provenance corruption after stale LRU cleanup: %+v", pub)
	}

	// Verify the leftover Route B entry was actually evicted from the in-memory LRU.
	kvstore.RegisterHomeProvider(nil)
	if gotLRU, okLRU := coreauth.LookupAntigravityModelEnum(t.Context(), auth, "gemini-3-flash"); okLRU {
		t.Fatalf("expected leftover stale Route B LRU snapshot to be deleted, still got (%q, %v)", gotLRU, okLRU)
	}
}

func TestAntigravityAICodeReviewFindingsCatalogGatesStrictDenialsAndSharedCooldown(t *testing.T) {
	t.Run("explicit discovery enforces all fetchConfig catalog gates", func(t *testing.T) {
		gateFailures := []struct {
			name    string
			payload string
		}{
			{name: "empty_object", payload: `{}`},
			{name: "missing_agySurfaceConfig", payload: `{"availableExperiences":[{"name":"exp-a","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}]}`},
			{name: "empty_availableExperiences", payload: `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-a"]}},"availableExperiences":[]}`},
			{name: "missing_experience_surfaceConfig", payload: `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-a"]}},"availableExperiences":[{"name":"exp-a","model":{"modelId":"gemini-3-flash"}}]}`},
			{name: "malformed_model_enum", payload: `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-a"]}},"availableExperiences":[{"name":"exp-a","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_WITH-DASH"}}]}`},
		}
		for _, tc := range gateFailures {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
				t.Cleanup(func() {
					resetAntigravityCapabilityCache()
					resetAntigravityAICodeProbeCaches()
				})
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"access_token":"tok-gate","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
				}))
				t.Cleanup(tokenSrv.Close)

				aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, tc.payload)
				}))
				t.Cleanup(aicodeSrv.Close)

				v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
				}))
				t.Cleanup(v1internalSrv.Close)

				origTokenEP := antigravityAICodeTokenEndpoint
				origProdEP := antigravityAICodeProdEndpoint
				antigravityAICodeTokenEndpoint = tokenSrv.URL
				antigravityAICodeProdEndpoint = aicodeSrv.URL
				t.Cleanup(func() {
					antigravityAICodeTokenEndpoint = origTokenEP
					antigravityAICodeProdEndpoint = origProdEP
				})

				manager := coreauth.NewManager(nil, nil, nil)
				cfg := &config.Config{}
				cfg.Antigravity.AICodeEndpointMode = "v1alpha"
				svc := &Service{cfg: cfg, coreManager: manager}
				cred := antigravityTestAuth("gate-fail-"+tc.name, v1internalSrv.URL)
				cred.Metadata["refresh_token"] = "rt-gate-" + tc.name
				auth, errReg := manager.Register(t.Context(), cred)
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

				svc.registerModelsForAuth(t.Context(), auth)
				svc.WaitAntigravityProbes()

				if GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
					t.Fatalf("%s: catalog gate failure activated the legacy route", tc.name)
				}
				sel := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
				if sel.AICodeExperience != "" || sel.AICodeFlagsLoaded {
					t.Fatalf("%s: invalid fetchConfig leaked AICode metadata: %+v", tc.name, sel)
				}
			})
		}
	})

	t.Run("location, permission and strict policy denials clear stale catalogs without legacy fallback", func(t *testing.T) {
		for _, mode := range []string{"location_not_eligible", "backend_403", "strict_tos_denial"} {
			t.Run(mode, func(t *testing.T) {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
				t.Cleanup(func() {
					resetAntigravityCapabilityCache()
					resetAntigravityAICodeProbeCaches()
				})
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				var phase2 atomic.Bool
				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"access_token":"tok-prop","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
				}))
				t.Cleanup(tokenSrv.Close)

				aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if phase2.Load() {
						w.WriteHeader(http.StatusForbidden)
						switch mode {
						case "location_not_eligible":
							_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
						case "backend_403":
							_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"backend denied"}}`)
						case "strict_tos_denial":
							_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`)
						}
						return
					}
					if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
						_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
						return
					}
					_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-p1"]}},"availableExperiences":[{"name":"exp-p1","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}],"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
				}))
				t.Cleanup(aicodeSrv.Close)

				v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
				}))
				t.Cleanup(v1internalSrv.Close)

				origTokenEP := antigravityAICodeTokenEndpoint
				origProdEP := antigravityAICodeProdEndpoint
				antigravityAICodeTokenEndpoint = tokenSrv.URL
				antigravityAICodeProdEndpoint = aicodeSrv.URL
				t.Cleanup(func() {
					antigravityAICodeTokenEndpoint = origTokenEP
					antigravityAICodeProdEndpoint = origProdEP
				})

				manager := coreauth.NewManager(nil, nil, nil)
				cfg := &config.Config{}
				cfg.Antigravity.AICodeEndpointMode = "v1alpha"
				svc := &Service{cfg: cfg, coreManager: manager}
				cred := antigravityTestAuth("prop-"+mode, v1internalSrv.URL)
				cred.Metadata["refresh_token"] = "rt-prop-" + mode
				auth, errReg := manager.Register(t.Context(), cred)
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

				// Phase 1: healthy AICode catalog + tier published.
				svc.registerModelsForAuth(t.Context(), auth)
				svc.WaitAntigravityProbes()
				sel1 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
				if sel1.AICodeUserTier != "g1-pro-tier" || !sel1.AICodeJetskiEnabled {
					t.Fatalf("Phase 1 selection = %+v, want g1-pro-tier & jetski=true", sel1)
				}

				// Phase 2: trigger 403 mode.
				phase2.Store(true)
				key := svc.antigravityCapabilityKey(auth)
				antigravityCapabilityMu.Lock()
				entry := antigravityCapabilityCache[key]
				entry.expiresAt = time.Time{}
				antigravityCapabilityCache[key] = entry
				antigravityCapabilityMu.Unlock()

				svc.refreshAntigravityModels(t.Context())
				svc.WaitAntigravityProbes()

				sel2 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
				if sel2.AICodeUserTier != "" || sel2.AICodeJetskiEnabled || sel2.AICodeFlagsLoaded || sel2.AICodeExperience != "" {
					t.Fatalf("%s Phase 2 leaked stale AICode metadata: %+v", mode, sel2)
				}
				if meta, okMeta := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), auth); okMeta && !meta.IsEmpty() {
					t.Fatalf("%s left stale AICode metadata: %+v", mode, meta)
				}
				if GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
					t.Fatalf("%s kept a model after denial", mode)
				}
			})
		}
	})

	t.Run("invalid token grants remain auth errors without arming the shared scope cooldown", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "zero_expires_in", body: `{"access_token":"tok-zero","expires_in":0,"scope":"https://www.googleapis.com/auth/aicode"}`},
			{name: "negative_expires_in", body: `{"access_token":"tok-neg","expires_in":-5,"scope":"https://www.googleapis.com/auth/aicode"}`},
			{name: "empty_access_token", body: `{"access_token":"","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
				t.Cleanup(func() {
					resetAntigravityCapabilityCache()
					resetAntigravityAICodeProbeCaches()
				})
				baseTime := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
				origNow := antigravityNowFunc
				antigravityNowFunc = func() time.Time { return baseTime }
				t.Cleanup(func() { antigravityNowFunc = origNow })

				var tokenHits atomic.Int32
				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					tokenHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, tc.body)
				}))
				t.Cleanup(tokenSrv.Close)

				origTokenEP := antigravityAICodeTokenEndpoint
				antigravityAICodeTokenEndpoint = tokenSrv.URL
				t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

				auth := antigravityTestAuth("probe-token-edge-"+tc.name, "https://daily-cloudcode-pa.googleapis.com")
				rt := "rt-edge-" + tc.name
				auth.Metadata["refresh_token"] = rt
				sharedKey := antigravityAICodeProbeCredentialKey(auth, rt)
				_, status, errTok := acquireAntigravityAICodeAccessToken(t.Context(), sharedKey, rt, "")
				if errTok == nil || status != sdkauth.AntigravityProbeStatusAuthError {
					t.Fatalf("%s status=%v err=%v, want AuthError", tc.name, status, errTok)
				}
				if sharedKey != helps.AntigravityAICodeCacheKey(auth, "") {
					t.Fatalf("%s probe key %q != executor key %q", tc.name, sharedKey, helps.AntigravityAICodeCacheKey(auth, ""))
				}
				if helps.IsAntigravityAICodeScopeCooldown(sharedKey, baseTime.Add(30*time.Minute)) {
					t.Fatalf("%s unexpected shared 1h scope cooldown", tc.name)
				}
				if tokenHits.Load() != 1 {
					t.Fatalf("%s tokenHits = %d, want 1", tc.name, tokenHits.Load())
				}
			})
		}

		// Marking scope missing from helps immediately evicts sdk/cliproxy probe token cache and activates probe cooldown.
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(resetAntigravityAICodeProbeCaches)
		now := time.Date(2026, 11, 29, 13, 0, 0, 0, time.UTC)
		auth := antigravityTestAuth("shared-evict", "https://daily-cloudcode-pa.googleapis.com")
		auth.Metadata["refresh_token"] = "rt-shared-evict"
		sharedKey := antigravityAICodeProbeCredentialKey(auth, "rt-shared-evict")
		antigravityAICodeTokenCache.Set(sharedKey, antigravityAICodeProbeTokenEntry{
			accessToken: "cached-probe-tok",
			expiresAt:   now.Add(time.Hour),
		})
		helps.MarkAntigravityAICodeScopeMissing(sharedKey, now, antigravityAICodeScopeCooldown)
		if _, stillCached := antigravityAICodeTokenCache.Get(sharedKey); stillCached {
			t.Fatal("expected helps.MarkAntigravityAICodeScopeMissing eviction hook to evict antigravityAICodeTokenCache")
		}
		if !isAntigravityAICodeScopeCooldown(sharedKey, now.Add(59*time.Minute)) {
			t.Fatal("expected model probe to observe shared cooldown marked via helps")
		}
	})

	t.Run("Round2_Finding2_InFlightProbeTokenExchangeDiscardsTokenOnConcurrentCooldown", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		baseTime := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time { return baseTime }
		t.Cleanup(func() { antigravityNowFunc = origNow })

		exchangeEntered := make(chan struct{})
		releaseExchange := make(chan struct{})
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(exchangeEntered)
			<-releaseExchange
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"stale-inflight-probe-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

		auth := antigravityTestAuth("probe-inflight-race", "https://daily-cloudcode-pa.googleapis.com")
		rt := "rt-probe-inflight-race"
		auth.Metadata["refresh_token"] = rt
		sharedKey := antigravityAICodeProbeCredentialKey(auth, rt)

		type res struct {
			tok    string
			status sdkauth.AntigravityProbeStatus
			err    error
		}
		done := make(chan res, 1)
		go func() {
			tok, st, errTok := acquireAntigravityAICodeAccessToken(t.Context(), sharedKey, rt, "")
			done <- res{tok: tok, status: st, err: errTok}
		}()

		<-exchangeEntered
		// Activate shared 1h cooldown while /token exchange is in flight.
		helps.MarkAntigravityAICodeScopeMissing(sharedKey, baseTime, antigravityAICodeScopeCooldown)
		close(releaseExchange)

		got := <-done
		if got.err == nil || got.tok != "" || got.status != sdkauth.AntigravityProbeStatusScopeInsufficient {
			t.Fatalf("acquireAntigravityAICodeAccessToken() = (%q, %v, %v), want (empty, ScopeInsufficient, err)", got.tok, got.status, got.err)
		}
		if cached, ok := antigravityAICodeTokenCache.Get(sharedKey); ok {
			t.Fatalf("stale in-flight probe token must NOT be cached: %+v", cached)
		}
		if !helps.IsAntigravityAICodeScopeCooldown(sharedKey, baseTime.Add(30*time.Minute)) {
			t.Fatal("shared cooldown must remain active")
		}
	})

	t.Run("Round2_Finding5_LocationNotEligibleAndBackend403RevokeStaleAICodeMetaEvenWhenV1InternalFails503", func(t *testing.T) {
		for _, mode := range []string{"location_not_eligible", "backend_403"} {
			for _, clearSnapshotEnums := range []bool{false, true} {
				name := mode
				if clearSnapshotEnums {
					name += "_seeded_no_snapshot_enums"
				}
				t.Run(name, func(t *testing.T) {
					resetAntigravityCapabilityCache()
					resetAntigravityAICodeProbeCaches()
					t.Cleanup(func() {
						resetAntigravityCapabilityCache()
						resetAntigravityAICodeProbeCaches()
					})
					t.Setenv("USE_AICODE", "")
					t.Setenv("AICODE_ENDPOINT_URL", "")

					var phase2 atomic.Bool
					tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						_, _ = fmt.Fprint(w, `{"access_token":"tok-f5","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
					}))
					t.Cleanup(tokenSrv.Close)

					aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						if phase2.Load() {
							w.WriteHeader(http.StatusForbidden)
							if mode == "location_not_eligible" {
								_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
							} else {
								_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"backend denied"}}`)
							}
							return
						}
						if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
							_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
							return
						}
						_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-p1"]}},"availableExperiences":[{"name":"exp-p1","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}],"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
					}))
					t.Cleanup(aicodeSrv.Close)

					v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						if phase2.Load() {
							w.WriteHeader(http.StatusServiceUnavailable)
							_, _ = fmt.Fprint(w, `{"error":{"code":503,"status":"UNAVAILABLE","message":"v1internal down"}}`)
							return
						}
						_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
					}))
					t.Cleanup(v1internalSrv.Close)

					origTokenEP := antigravityAICodeTokenEndpoint
					origProdEP := antigravityAICodeProdEndpoint
					antigravityAICodeTokenEndpoint = tokenSrv.URL
					antigravityAICodeProdEndpoint = aicodeSrv.URL
					t.Cleanup(func() {
						antigravityAICodeTokenEndpoint = origTokenEP
						antigravityAICodeProdEndpoint = origProdEP
					})

					manager := coreauth.NewManager(nil, nil, nil)
					cfg := &config.Config{}
					cfg.Antigravity.AICodeEndpointMode = "v1alpha"
					svc := &Service{cfg: cfg, coreManager: manager}
					cred := antigravityTestAuth("f5-"+name, v1internalSrv.URL)
					cred.Metadata["refresh_token"] = "rt-f5-" + name
					auth, errReg := manager.Register(t.Context(), cred)
					if errReg != nil {
						t.Fatalf("Register() error = %v", errReg)
					}
					t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

					// Phase 1: healthy AICode catalog + tier published.
					svc.registerModelsForAuth(t.Context(), auth)
					svc.WaitAntigravityProbes()
					sel1 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
					if sel1.AICodeUserTier != "g1-pro-tier" || !sel1.AICodeJetskiEnabled || sel1.AICodeExperience != "exp-p1" || !sel1.AICodeFlagsLoaded {
						t.Fatalf("Phase 1 selection = %+v, want active AICode metadata", sel1)
					}

					// Phase 2: AICode returns LOCATION_NOT_ELIGIBLE / backend 403 AND v1internal returns 503.
					phase2.Store(true)
					key := svc.antigravityCapabilityKey(auth)
					antigravityCapabilityMu.Lock()
					entry := antigravityCapabilityCache[key]
					entry.expiresAt = time.Time{}
					if clearSnapshotEnums {
						entry.snapshotEnums = nil
					}
					antigravityCapabilityCache[key] = entry
					antigravityCapabilityMu.Unlock()

					svc.refreshAntigravityModels(t.Context())
					svc.WaitAntigravityProbes()

					sel2 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
					if sel2.AICodeUserTier != "" || sel2.AICodeJetskiEnabled || sel2.AICodeFlagsLoaded || sel2.AICodeExperience != "" {
						t.Fatalf("%s Phase 2 leaked stale AICode metadata in live selection: %+v", name, sel2)
					}
					if meta, okMeta := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), auth); okMeta {
						if meta.UserTier != "" || meta.FlagsLoaded || len(meta.Experiences) > 0 || len(meta.ExperimentFlags) > 0 {
							t.Fatalf("%s Phase 2 left stale AICode metadata in KV snapshot: %+v", name, meta)
						}
					}
					if GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
						t.Fatalf("%s retained a model after permission denial", name)
					}
				})
			}
		}
	})

	t.Run("Round3_Finding1_LocationAndBackendDenialsRevokeExplicitCatalog", func(t *testing.T) {
		for _, mode := range []string{"location_not_eligible", "backend_403"} {
			t.Run(mode, func(t *testing.T) {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
				t.Cleanup(func() {
					resetAntigravityCapabilityCache()
					resetAntigravityAICodeProbeCaches()
				})
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				var phase2 atomic.Bool
				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"access_token":"tok-r3-f1","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
				}))
				t.Cleanup(tokenSrv.Close)

				aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if phase2.Load() {
						w.WriteHeader(http.StatusForbidden)
						if mode == "location_not_eligible" {
							_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
						} else {
							_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"backend denied"}}`)
						}
						return
					}
					if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
						_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
						return
					}
					_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-r3-f1"]}},"availableExperiences":[{"name":"exp-r3-f1","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}],"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
				}))
				t.Cleanup(aicodeSrv.Close)

				v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					t.Error("explicit v1alpha probe used v1internal")
					w.Header().Set("Content-Type", "application/json")
					if phase2.Load() {
						// HTTP 200 with ONLY webSearchModelIds (ModelIDs == nil).
						_, _ = fmt.Fprint(w, `{"webSearchModelIds":["gemini-3-flash"]}`)
						return
					}
					_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
				}))
				t.Cleanup(v1internalSrv.Close)

				origTokenEP := antigravityAICodeTokenEndpoint
				origProdEP := antigravityAICodeProdEndpoint
				antigravityAICodeTokenEndpoint = tokenSrv.URL
				antigravityAICodeProdEndpoint = aicodeSrv.URL
				t.Cleanup(func() {
					antigravityAICodeTokenEndpoint = origTokenEP
					antigravityAICodeProdEndpoint = origProdEP
				})

				manager := coreauth.NewManager(nil, nil, nil)
				cfg := &config.Config{}
				cfg.Antigravity.AICodeEndpointMode = "v1alpha"
				svc := &Service{cfg: cfg, coreManager: manager}
				cred := antigravityTestAuth("r3-f1-"+mode, v1internalSrv.URL)
				cred.Metadata["refresh_token"] = "rt-r3-f1-" + mode
				auth, errReg := manager.Register(t.Context(), cred)
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

				// Phase 1: healthy AICode catalog + paid tier published.
				svc.registerModelsForAuth(t.Context(), auth)
				svc.WaitAntigravityProbes()
				sel1 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
				if sel1.AICodeUserTier != "g1-pro-tier" || !sel1.AICodeJetskiEnabled || !sel1.AICodeFlagsLoaded {
					t.Fatalf("Phase 1 selection = %+v, want active AICode metadata", sel1)
				}

				// Phase 2: fetchConfig LOCATION_NOT_ELIGIBLE / backend 403 must revoke the selected catalog.
				phase2.Store(true)
				key := svc.antigravityCapabilityKey(auth)
				antigravityCapabilityMu.Lock()
				entry := antigravityCapabilityCache[key]
				entry.expiresAt = time.Time{}
				antigravityCapabilityCache[key] = entry
				antigravityCapabilityMu.Unlock()

				svc.refreshAntigravityModels(t.Context())
				svc.WaitAntigravityProbes()

				sel2 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
				if sel2.AICodeUserTier != "" || sel2.AICodeJetskiEnabled || sel2.AICodeFlagsLoaded || sel2.AICodeExperience != "" {
					t.Fatalf("%s Phase 2 leaked stale AICode metadata when v1internal returned webSearchModelIds-only 200: %+v", mode, sel2)
				}
				if meta, okMeta := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), auth); okMeta {
					if meta.UserTier != "" || meta.FlagsLoaded || len(meta.Experiences) > 0 || len(meta.ExperimentFlags) > 0 {
						t.Fatalf("%s Phase 2 left stale AICode metadata in KV snapshot: %+v", mode, meta)
					}
				}
				if GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
					t.Fatalf("%s retained rejected v1alpha model gemini-3-flash", mode)
				}
			})
		}
	})

	t.Run("Round3_Finding2_ForceAICodeKVClearRetriesAfterDenial", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(func() {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
		})
		t.Setenv("USE_AICODE", "")
		t.Setenv("AICODE_ENDPOINT_URL", "")

		backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "r3-f2-kv-retry.db"))
		if errOpen != nil {
			t.Fatalf("OpenBoltStore() error = %v", errOpen)
		}
		t.Cleanup(func() {
			if errClose := backend.Close(); errClose != nil {
				t.Errorf("BoltStore.Close() error = %v", errClose)
			}
		})
		flakyKV := &failingDelAntigravityKVClient{KVClient: backend}
		kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return flakyKV, true, nil })
		t.Cleanup(func() { kvstore.RegisterHomeProvider(nil) })

		var clockMu sync.Mutex
		currentTime := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return currentTime
		}
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var alphaCalls atomic.Int32
		var phase atomic.Int32 // 1=healthy, 2=LOCATION_NOT_ELIGIBLE, 3=transient 503
		phase.Store(1)

		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"tok-r3-f2","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			alphaCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			switch phase.Load() {
			case 2:
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
				return
			case 3:
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = fmt.Fprint(w, `{"error":{"code":503,"status":"UNAVAILABLE","message":"transient aicode 503"}}`)
				return
			}
			if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
				_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-r3-f2"]}},"availableExperiences":[{"name":"exp-r3-f2","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}],"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
		}))
		t.Cleanup(aicodeSrv.Close)

		v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("explicit v1alpha probe used v1internal")
			w.Header().Set("Content-Type", "application/json")
			if phase.Load() >= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = fmt.Fprint(w, `{"error":{"code":503,"status":"UNAVAILABLE","message":"v1internal down"}}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
		}))
		t.Cleanup(v1internalSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		manager := coreauth.NewManager(nil, nil, nil)
		cfg := &config.Config{}
		cfg.Antigravity.AICodeEndpointMode = "v1alpha"
		svc := &Service{cfg: cfg, coreManager: manager}
		cred := antigravityTestAuth("r3-f2-kv-retry", v1internalSrv.URL)
		cred.Metadata["refresh_token"] = "rt-r3-f2"
		auth, errReg := manager.Register(t.Context(), cred)
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

		// Phase 1: healthy AICode catalog written to BoltStore KV.
		svc.registerModelsForAuth(t.Context(), auth)
		svc.WaitAntigravityProbes()
		if meta1, okMeta1 := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), auth); !okMeta1 || meta1.UserTier != "g1-pro-tier" {
			t.Fatalf("Phase 1 KV AICode snapshot = (%+v, %v), want active g1-pro-tier snapshot", meta1, okMeta1)
		}

		// Phase 2: Revoke the selected catalog despite a failed KV delete.
		flakyKV.failDel.Store(true)
		phase.Store(2)
		key := svc.antigravityCapabilityKey(auth)
		antigravityCapabilityMu.Lock()
		entry := antigravityCapabilityCache[key]
		entry.expiresAt = time.Time{}
		entry.snapshotEnums = nil
		antigravityCapabilityCache[key] = entry
		antigravityCapabilityMu.Unlock()

		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()

		antigravityCapabilityMu.RLock()
		pub2, hasPub2 := svc.antigravityPublishedSnapshots[auth.ID]
		antigravityCapabilityMu.RUnlock()
		if !hasPub2 || !pub2.pendingKVClear || !pub2.pendingKVClearAICodeForce {
			t.Fatalf("Phase 2 expected pendingKVClear=true & pendingKVClearAICodeForce=true, got (%+v, %v)", pub2, hasPub2)
		}
		// KV delete failed, so stale snapshot is still in BoltStore temporarily.
		if meta2, okMeta2 := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), auth); !okMeta2 || meta2.UserTier != "g1-pro-tier" {
			t.Fatalf("Phase 2 expected stale KV snapshot still present after failed KVDel, got (%+v, %v)", meta2, okMeta2)
		}

		if GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") || !coreauth.IsAntigravityAICodeMetadataSuppressed(auth.ID) {
			t.Fatal("failed KV delete must not keep the denied catalog live")
		}
		// Phase 3: Retry the local delete during backoff without probing either endpoint.
		flakyKV.failDel.Store(false)
		phase.Store(3)
		beforeAlpha, beforeDel := alphaCalls.Load(), flakyKV.delAttempts.Load()
		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()
		if alphaCalls.Load() != beforeAlpha || flakyKV.delAttempts.Load() <= beforeDel {
			t.Fatal("expected a KV delete retry without an upstream probe")
		}
		if meta3, okMeta3 := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), auth); okMeta3 {
			t.Fatalf("Phase 3 failed to delete stale AICode KV snapshot on retry: %+v", meta3)
		}
		antigravityCapabilityMu.RLock()
		pub3 := svc.antigravityPublishedSnapshots[auth.ID]
		antigravityCapabilityMu.RUnlock()
		if pub3.pendingKVClear || pub3.pendingKVClearAICodeForce {
			t.Fatalf("Phase 3 did not clear pendingKVClear flags after KV delete succeeded: %+v", pub3)
		}

		// Phase 4: A later transient error still cannot recover the denied entitlement.
		clockMu.Lock()
		currentTime = currentTime.Add(2 * time.Hour)
		clockMu.Unlock()
		svc.refreshAntigravityModels(t.Context())
		svc.WaitAntigravityProbes()
		if alphaCalls.Load() != beforeAlpha+1 || GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
			t.Fatal("transient fetchConfig restored a denied catalog")
		}
		sel := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
		if sel.AICodeUserTier != "" || sel.AICodeJetskiEnabled || sel.AICodeFlagsLoaded || sel.AICodeExperience != "" {
			t.Fatalf("Phase 4 live selection leaked stale AICode metadata: %+v", sel)
		}
	})

	t.Run("Round4_PendingKVClearBlocksStaleKVInheritance", func(t *testing.T) {
		for _, kvWriteFails := range []bool{false, true} {
			name := "kv_write_succeeds"
			if kvWriteFails {
				name = "kv_write_fails"
			}
			t.Run(name, func(t *testing.T) {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
				t.Cleanup(func() {
					resetAntigravityCapabilityCache()
					resetAntigravityAICodeProbeCaches()
				})
				t.Setenv("USE_AICODE", "")
				t.Setenv("AICODE_ENDPOINT_URL", "")

				backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "r4-kv-"+name+".db"))
				if errOpen != nil {
					t.Fatalf("OpenBoltStore() error = %v", errOpen)
				}
				t.Cleanup(func() {
					if errClose := backend.Close(); errClose != nil {
						t.Errorf("BoltStore.Close() error = %v", errClose)
					}
				})
				flakyKV := &failingDelAntigravityKVClient{KVClient: backend}
				kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return flakyKV, true, nil })
				t.Cleanup(func() { kvstore.RegisterHomeProvider(nil) })

				var clockMu sync.Mutex
				currentTime := time.Date(2026, 11, 29, 19, 0, 0, 0, time.UTC)
				origNow := antigravityNowFunc
				antigravityNowFunc = func() time.Time {
					clockMu.Lock()
					defer clockMu.Unlock()
					return currentTime
				}
				t.Cleanup(func() { antigravityNowFunc = origNow })

				// A healthy v1alpha catalog is denied, then returns a temporary error.
				// Only a freshly validated v1alpha catalog may replace it.
				var phase atomic.Int32
				phase.Store(1)

				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"access_token":"tok-r4-`+name+`","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
				}))
				t.Cleanup(tokenSrv.Close)

				aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch phase.Load() {
					case 2:
						w.WriteHeader(http.StatusForbidden)
						_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
						return
					case 3:
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = fmt.Fprint(w, `{"error":{"code":503,"status":"UNAVAILABLE","message":"transient aicode 503"}}`)
						return
					case 4:
						if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-r4-fresh"]}},"availableExperiences":[{"name":"exp-r4-fresh","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}]}`)
						return
					}
					if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
						_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
						return
					}
					_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-r4"]}},"availableExperiences":[{"name":"exp-r4","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}],"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
				}))
				t.Cleanup(aicodeSrv.Close)

				v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					t.Error("explicit v1alpha probe used v1internal")
					w.Header().Set("Content-Type", "application/json")
					if phase.Load() == 2 {
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = fmt.Fprint(w, `{"error":{"code":503,"status":"UNAVAILABLE","message":"v1internal down"}}`)
						return
					}
					_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
				}))
				t.Cleanup(v1internalSrv.Close)

				origTokenEP := antigravityAICodeTokenEndpoint
				origProdEP := antigravityAICodeProdEndpoint
				antigravityAICodeTokenEndpoint = tokenSrv.URL
				antigravityAICodeProdEndpoint = aicodeSrv.URL
				t.Cleanup(func() {
					antigravityAICodeTokenEndpoint = origTokenEP
					antigravityAICodeProdEndpoint = origProdEP
				})

				manager := coreauth.NewManager(nil, nil, nil)
				cfg := &config.Config{}
				cfg.Antigravity.AICodeEndpointMode = "v1alpha"
				svc := &Service{cfg: cfg, coreManager: manager}
				cred := antigravityTestAuth("r4-pending-kv-"+name, v1internalSrv.URL)
				cred.Metadata["refresh_token"] = "rt-r4-" + name
				auth, errReg := manager.Register(t.Context(), cred)
				if errReg != nil {
					t.Fatalf("Register() error = %v", errReg)
				}
				t.Cleanup(func() {
					svc.shutdownAntigravitySnapshotTracking()
					GlobalModelRegistry().UnregisterClient(auth.ID)
				})

				// Phase 1: AICode succeeds (tier="g1-pro-tier", jetski=true) and persists to KV.
				svc.registerModelsForAuth(t.Context(), auth)
				svc.WaitAntigravityProbes()
				sel1 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
				if sel1.AICodeUserTier != "g1-pro-tier" || !sel1.AICodeJetskiEnabled || !sel1.AICodeFlagsLoaded || sel1.AICodeExperience != "exp-r4" {
					t.Fatalf("Phase 1 selection = %+v, want active g1-pro-tier + jetski=true", sel1)
				}
				if meta1, okMeta1 := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), auth); !okMeta1 || meta1.UserTier != "g1-pro-tier" || !meta1.ExperimentFlags[coreauth.AntigravityAICodeFlagUseJetskiEndpoint] {
					t.Fatalf("Phase 1 KV AICode snapshot = (%+v, %v), want persisted g1-pro-tier + jetski=true", meta1, okMeta1)
				}

				// Phase 2: fetchConfig LOCATION_NOT_ELIGIBLE + KV delete fails -> pendingKVClearAICodeForce=true.
				flakyKV.failDel.Store(true)
				phase.Store(2)
				key := svc.antigravityCapabilityKey(auth)
				antigravityCapabilityMu.Lock()
				entry := antigravityCapabilityCache[key]
				entry.expiresAt = time.Time{}
				entry.snapshotEnums = nil
				antigravityCapabilityCache[key] = entry
				antigravityCapabilityMu.Unlock()

				svc.refreshAntigravityModels(t.Context())
				svc.WaitAntigravityProbes()

				antigravityCapabilityMu.RLock()
				pub2, hasPub2 := svc.antigravityPublishedSnapshots[auth.ID]
				antigravityCapabilityMu.RUnlock()
				if !hasPub2 || !pub2.pendingKVClear || !pub2.pendingKVClearAICodeForce {
					t.Fatalf("Phase 2 expected pendingKVClear=true & pendingKVClearAICodeForce=true, got (%+v, %v)", pub2, hasPub2)
				}
				if meta2, okMeta2 := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), auth); !okMeta2 || meta2.UserTier != "g1-pro-tier" {
					t.Fatalf("Phase 2 expected stale KV snapshot still present after failed KVDel, got (%+v, %v)", meta2, okMeta2)
				}

				// Phase 3: With KV deletion still unavailable, a transient probe may not restore anything.
				phase.Store(3)
				clockMu.Lock()
				currentTime = currentTime.Add(2 * time.Hour)
				clockMu.Unlock()
				svc.refreshAntigravityModels(t.Context())
				svc.WaitAntigravityProbes()
				cached := svc.cachedAntigravityHints(auth)
				if !cached.strictAICodeDenial || cached.hasAICodeMetadata() || cached.ModelIDs != nil || GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
					t.Fatalf("transient probe restored a denied catalog: %+v", cached)
				}
				checkSuppressed := func() {
					t.Helper()
					if !coreauth.IsAntigravityAICodeMetadataSuppressed(auth.ID) {
						t.Fatal("stale KV snapshot is not suppressed")
					}
					sel := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
					if sel.AICodeUserTier != "" || sel.AICodeJetskiEnabled || sel.AICodePreprodEnabled || sel.AICodeFlagsLoaded ||
						len(sel.AICodeExperimentFlags) > 0 || sel.AICodeSurfaceConfig != nil || sel.AICodeExperience != "" {
						t.Fatalf("live selection inherited metadata from the pending-delete snapshot: %+v", sel)
					}
				}
				checkSuppressed()

				// Phase 4: A fresh config without a verified license must not inherit the old tier,
				// even if the old snapshot remains in KV or overwriting it fails.
				flakyKV.failSet.Store(kvWriteFails)
				phase.Store(4)
				clockMu.Lock()
				currentTime = currentTime.Add(2 * time.Hour)
				clockMu.Unlock()
				svc.refreshAntigravityModels(t.Context())
				svc.WaitAntigravityProbes()

				antigravityCapabilityMu.RLock()
				pub4 := svc.antigravityPublishedSnapshots[auth.ID]
				entry4 := antigravityCapabilityCache[key]
				antigravityCapabilityMu.RUnlock()
				if entry4.hints.aicodeUserTier != "" || entry4.snapshotAICodeMeta == nil || entry4.snapshotAICodeMeta.UserTier != "" ||
					entry4.hints.aicodeExperiences["gemini-3-flash"] != "exp-r4-fresh" || !GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-3-flash") {
					t.Fatalf("fresh validation did not register a clean catalog: %+v", entry4.hints)
				}
				if kvWriteFails {
					if !pub4.pendingKVClear || !pub4.pendingKVClearAICodeForce {
						t.Fatalf("failed write forgot the pending KV clear: %+v", pub4)
					}
					checkSuppressed()
					flakyKV.failSet.Store(false)
					svc.refreshAntigravityModels(t.Context())
					svc.WaitAntigravityProbes()
				}
				antigravityCapabilityMu.RLock()
				final := svc.antigravityPublishedSnapshots[auth.ID]
				antigravityCapabilityMu.RUnlock()
				if final.pendingKVClear || final.pendingKVClearAICodeForce || coreauth.IsAntigravityAICodeMetadataSuppressed(auth.ID) {
					t.Fatalf("clean KV publication did not retire suppression: %+v", final)
				}
				meta, okMeta := coreauth.LookupAntigravityAICodeSnapshot(t.Context(), auth)
				if !okMeta || meta.UserTier != "" || meta.Experiences["gemini-3-flash"] != "exp-r4-fresh" {
					t.Fatalf("clean KV snapshot is missing or inherited stale metadata: %+v", meta)
				}
				sel := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
				if sel.Enum != "MODEL_PLACEHOLDER_M18" || sel.AICodeUserTier != "" || sel.AICodeJetskiEnabled || sel.AICodeExperience != "exp-r4-fresh" {
					t.Fatalf("live selection did not use the clean KV publication: %+v", sel)
				}
			})
		}

		t.Run("fresh_fetchConfig_200_with_fetchLicenses_503_does_not_inherit_stale_tier", func(t *testing.T) {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(func() {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
			})
			t.Setenv("USE_AICODE", "")
			t.Setenv("AICODE_ENDPOINT_URL", "")

			backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "r4-kv-lic503.db"))
			if errOpen != nil {
				t.Fatalf("OpenBoltStore() error = %v", errOpen)
			}
			t.Cleanup(func() {
				if errClose := backend.Close(); errClose != nil {
					t.Errorf("BoltStore.Close() error = %v", errClose)
				}
			})
			flakyKV := &failingDelAntigravityKVClient{KVClient: backend}
			kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return flakyKV, true, nil })
			t.Cleanup(func() { kvstore.RegisterHomeProvider(nil) })

			var clockMu sync.Mutex
			currentTime := time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)
			origNow := antigravityNowFunc
			antigravityNowFunc = func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return currentTime
			}
			t.Cleanup(func() { antigravityNowFunc = origNow })

			var phase atomic.Int32
			phase.Store(1)

			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"access_token":"tok-r4-lic503","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
			}))
			t.Cleanup(tokenSrv.Close)

			aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch phase.Load() {
				case 2:
					w.WriteHeader(http.StatusForbidden)
					_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
					return
				case 3:
					if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = fmt.Fprint(w, `{"error":{"code":503,"status":"UNAVAILABLE","message":"transient licenses 503"}}`)
						return
					}
					_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-r4-fresh"]}},"availableExperiences":[{"name":"exp-r4-fresh","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}],"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":false}]}}`)
					return
				}
				if r.URL.Path == sdkauth.AntigravityAICodeFetchLicensesPath {
					_, _ = fmt.Fprint(w, `{"licenses":[{"userTier":"g1-pro-tier"}]}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-r4-old"]}},"availableExperiences":[{"name":"exp-r4-old","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"MODEL_PLACEHOLDER_M18"}}],"experimentConfig":{"experimentFlags":[{"name":"use-aicode-jetski-endpoint","boolValue":true}]}}`)
			}))
			t.Cleanup(aicodeSrv.Close)

			v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("explicit v1alpha probe used v1internal")
				w.Header().Set("Content-Type", "application/json")
				if phase.Load() == 2 {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = fmt.Fprint(w, `{"error":{"code":503,"status":"UNAVAILABLE","message":"v1internal down"}}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`)
			}))
			t.Cleanup(v1internalSrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			origProdEP := antigravityAICodeProdEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			antigravityAICodeProdEndpoint = aicodeSrv.URL
			t.Cleanup(func() {
				antigravityAICodeTokenEndpoint = origTokenEP
				antigravityAICodeProdEndpoint = origProdEP
			})

			manager := coreauth.NewManager(nil, nil, nil)
			cfg := &config.Config{}
			cfg.Antigravity.AICodeEndpointMode = "v1alpha"
			svc := &Service{cfg: cfg, coreManager: manager}
			cred := antigravityTestAuth("r4-pending-kv-lic503", v1internalSrv.URL)
			cred.Metadata["refresh_token"] = "rt-r4-lic503"
			auth, errReg := manager.Register(t.Context(), cred)
			if errReg != nil {
				t.Fatalf("Register() error = %v", errReg)
			}
			t.Cleanup(func() {
				svc.shutdownAntigravitySnapshotTracking()
				GlobalModelRegistry().UnregisterClient(auth.ID)
			})

			// Phase 1: healthy AICode catalog with tier="g1-pro-tier" and jetski=true.
			svc.registerModelsForAuth(t.Context(), auth)
			svc.WaitAntigravityProbes()

			// Phase 2: LOCATION_NOT_ELIGIBLE + KVDel failure -> pendingKVClearAICodeForce=true.
			flakyKV.failDel.Store(true)
			phase.Store(2)
			key := svc.antigravityCapabilityKey(auth)
			antigravityCapabilityMu.Lock()
			entry := antigravityCapabilityCache[key]
			entry.expiresAt = time.Time{}
			entry.snapshotEnums = nil
			antigravityCapabilityCache[key] = entry
			antigravityCapabilityMu.Unlock()

			svc.refreshAntigravityModels(t.Context())
			svc.WaitAntigravityProbes()

			// Phase 3: fetchConfig freshly succeeds (jetski=false, exp-r4-fresh) while fetchLicenses
			// returns 503 and KVDel still fails; stale tier="g1-pro-tier" MUST NOT be inherited.
			phase.Store(3)
			clockMu.Lock()
			currentTime = currentTime.Add(2 * time.Hour)
			clockMu.Unlock()

			svc.refreshAntigravityModels(t.Context())
			svc.WaitAntigravityProbes()

			antigravityCapabilityMu.RLock()
			pub3 := svc.antigravityPublishedSnapshots[auth.ID]
			antigravityCapabilityMu.RUnlock()
			if pub3.pendingKVClear || pub3.pendingKVClearAICodeForce {
				t.Fatalf("Phase 3 expected pendingKVClear cleared after persisting fresh clean snapshot, got %+v", pub3)
			}
			sel3 := coreauth.SelectAntigravityModel(t.Context(), auth, "gemini-3-flash", "", nil)
			if sel3.AICodeUserTier != "" {
				t.Fatalf("Phase 3 inherited stale AICodeUserTier %q from pending-delete KV snapshot", sel3.AICodeUserTier)
			}
			if sel3.AICodeJetskiEnabled || sel3.AICodeExperience != "exp-r4-fresh" {
				t.Fatalf("Phase 3 selection = %+v, want fresh exp-r4-fresh with jetski=false and empty tier", sel3)
			}
		})
	})
}

func TestAntigravityServiceShutdownKeepsOtherServiceAICodeSuppression(t *testing.T) {
	for _, mode := range []string{"memory", "local-kv"} {
		for _, shareManager := range []bool{false, true} {
			topology := "separate-managers"
			if shareManager {
				topology = "shared-manager"
			}
			t.Run(mode+"/"+topology, func(t *testing.T) {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Fatal(errShutdown)
				}
				if mode == "local-kv" {
					backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "multi-svc-suppressed.db"))
					if errOpen != nil {
						t.Fatalf("OpenBoltStore() error = %v", errOpen)
					}
					kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return backend, true, nil })
					t.Cleanup(func() {
						kvstore.RegisterHomeProvider(nil)
						if errClose := backend.Close(); errClose != nil {
							t.Errorf("BoltStore.Close() error = %v", errClose)
						}
					})
				}
				t.Cleanup(func() {
					resetAntigravityCapabilityCache()
					resetAntigravityAICodeProbeCaches()
					if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
						t.Error(errShutdown)
					}
				})

				sharedID := "shared-aicode-suppressed-" + mode + "-" + topology
				managerA := coreauth.NewManager(nil, nil, nil)
				managerB := managerA
				if !shareManager {
					managerB = coreauth.NewManager(nil, nil, nil)
				}
				svcA := &Service{cfg: &config.Config{}, coreManager: managerA}
				svcB := &Service{cfg: &config.Config{}, coreManager: managerB}
				t.Cleanup(func() {
					svcA.shutdownAntigravitySnapshotTracking()
					svcB.shutdownAntigravitySnapshotTracking()
				})

				newCred := func() *coreauth.Auth {
					return &coreauth.Auth{
						ID:       sharedID,
						Provider: "antigravity",
						Metadata: map[string]any{"refresh_token": "rt-shared-" + mode + "-" + topology},
					}
				}
				authA, errRegA := managerA.Register(t.Context(), newCred())
				if errRegA != nil {
					t.Fatalf("managerA.Register() error = %v", errRegA)
				}
				authB := authA
				if !shareManager {
					var errRegB error
					authB, errRegB = managerB.Register(t.Context(), newCred())
					if errRegB != nil {
						t.Fatalf("managerB.Register() error = %v", errRegB)
					}
				}

				staleMeta := &coreauth.AntigravityAICodeCatalogMetadata{
					Experiences: map[string]string{"gemini-3-flash": "exp-shared"},
					SurfaceConfig: &coreauth.AntigravityAICodeSurfaceConfig{
						AgentExperiences: &coreauth.AntigravityAICodeExperienceGroup{
							ExperienceNames:   []string{"exp-shared"},
							DefaultExperience: "exp-shared",
						},
					},
					UserTier:         "g1-pro-tier",
					UserTierEndpoint: "https://daily-cloudcode-pa.sandbox.googleapis.com",
					ExperimentFlags: map[string]bool{
						coreauth.AntigravityAICodeFlagUseJetskiEndpoint:  true,
						coreauth.AntigravityAICodeFlagUsePreprodEndpoint: true,
					},
					FlagsLoaded: true,
				}
				if !managerB.StoreAntigravityModelCatalogFull(
					t.Context(),
					authB,
					map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
					nil,
					nil,
					nil,
					nil,
					staleMeta,
				) {
					t.Fatal("StoreAntigravityModelCatalogFull() = false")
				}

				baseline := coreauth.SelectAntigravityModel(t.Context(), authB, "gemini-3-flash", "", nil)
				if baseline.AICodeUserTier != "g1-pro-tier" || !baseline.AICodeJetskiEnabled || !baseline.AICodeFlagsLoaded {
					t.Fatalf("baseline selection = %+v, want stale AICode metadata present before suppression", baseline)
				}

				antigravityCapabilityMu.Lock()
				svcA.setAntigravityPublishedSnapshotLocked(sharedID, antigravityPublishedSnapshotRef{
					pendingKVClear:             true,
					pendingKVClearForce:        true,
					pendingKVClearAICodeForce:  true,
					pendingKVClearRegistration: authA.RegistrationEpoch,
				})
				svcB.setAntigravityPublishedSnapshotLocked(sharedID, antigravityPublishedSnapshotRef{
					pendingKVClear:             true,
					pendingKVClearForce:        true,
					pendingKVClearAICodeForce:  true,
					pendingKVClearRegistration: authB.RegistrationEpoch,
				})
				antigravityCapabilityMu.Unlock()

				// Shut down Service A; Service B's suppression for the shared authID must stay active.
				if errShutdown := svcA.Shutdown(t.Context()); errShutdown != nil {
					t.Fatalf("svcA.Shutdown() error = %v", errShutdown)
				}

				if !coreauth.IsAntigravityAICodeMetadataSuppressed(sharedID) {
					t.Fatalf("svcA.Shutdown() cleared suppression for shared authID %q while svcB still requires it", sharedID)
				}
				selB := coreauth.SelectAntigravityModel(t.Context(), authB, "gemini-3-flash", "", nil)
				if selB.Enum != "MODEL_PLACEHOLDER_M18" {
					t.Fatalf("svcB selection Enum = %q, want MODEL_PLACEHOLDER_M18", selB.Enum)
				}
				if selB.AICodeUserTier != "" ||
					selB.AICodeJetskiEnabled ||
					selB.AICodePreprodEnabled ||
					selB.AICodeFlagsLoaded ||
					len(selB.AICodeExperimentFlags) > 0 ||
					selB.AICodeSurfaceConfig != nil ||
					selB.AICodeExperience != "" {
					t.Fatalf("svcB SelectAntigravityModel leaked stale AICode metadata after svcA.Shutdown(): %+v", selB)
				}

				// Shutting down Service B must reclaim its suppression token cleanly.
				if errShutdown := svcB.Shutdown(t.Context()); errShutdown != nil {
					t.Fatalf("svcB.Shutdown() error = %v", errShutdown)
				}
				if coreauth.IsAntigravityAICodeMetadataSuppressed(sharedID) {
					t.Fatalf("suppression entry for %q leaked after both services shut down", sharedID)
				}
				restored := coreauth.SelectAntigravityModel(t.Context(), authB, "gemini-3-flash", "", nil)
				if restored.AICodeUserTier != "g1-pro-tier" || !restored.AICodeJetskiEnabled || restored.AICodeExperience != "exp-shared" {
					t.Fatalf("selection after both services shut down = %+v, want restored metadata", restored)
				}
			})
		}
	}
}

type antigravityServiceReloadTestStore struct {
	mu    sync.Mutex
	items []*coreauth.Auth
}

func (s *antigravityServiceReloadTestStore) List(_ context.Context) ([]*coreauth.Auth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*coreauth.Auth, 0, len(s.items))
	for _, item := range s.items {
		if item != nil {
			out = append(out, item.Clone())
		}
	}
	return out, nil
}

func (s *antigravityServiceReloadTestStore) Save(_ context.Context, auth *coreauth.Auth) (string, error) {
	if auth == nil {
		return "", nil
	}
	return auth.ID, nil
}

func (s *antigravityServiceReloadTestStore) Delete(_ context.Context, _ string) error {
	return nil
}

func TestAntigravityServiceGCPreservesPendingKVClearAndSuppressionAcrossInPlaceLoad(t *testing.T) {
	for _, mode := range []string{"memory", "local-kv"} {
		t.Run(mode, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Fatal(errShutdown)
			}
			if mode == "local-kv" {
				backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "gc-inplace-reload.db"))
				if errOpen != nil {
					t.Fatalf("OpenBoltStore() error = %v", errOpen)
				}
				kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return backend, true, nil })
				t.Cleanup(func() {
					kvstore.RegisterHomeProvider(nil)
					if errClose := backend.Close(); errClose != nil {
						t.Errorf("BoltStore.Close() error = %v", errClose)
					}
				})
			}
			t.Cleanup(func() {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
				if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
					t.Error(errShutdown)
				}
			})

			ccpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}}}`))
			}))
			defer ccpaSrv.Close()

			targetID := "gc-inplace-target-" + mode
			otherID := "gc-inplace-other-" + mode
			store := &antigravityServiceReloadTestStore{
				items: []*coreauth.Auth{
					{
						ID:         targetID,
						Provider:   "antigravity",
						Attributes: map[string]string{"base_url": ccpaSrv.URL},
						Metadata: map[string]any{
							"refresh_token": "rt-gc-target-" + mode,
							"access_token":  "token-gc-target-" + mode,
							"project_id":    "project-gc-target-" + mode,
						},
					},
					{
						ID:         otherID,
						Provider:   "antigravity",
						Attributes: map[string]string{"base_url": ccpaSrv.URL},
						Metadata: map[string]any{
							"refresh_token": "rt-gc-other-" + mode,
							"access_token":  "token-gc-other-" + mode,
							"project_id":    "project-gc-other-" + mode,
						},
					},
				},
			}

			manager := coreauth.NewManager(store, nil, nil)
			svc := &Service{cfg: &config.Config{}, coreManager: manager}
			t.Cleanup(func() {
				svc.shutdownAntigravitySnapshotTracking()
				GlobalModelRegistry().UnregisterClient(targetID)
				GlobalModelRegistry().UnregisterClient(otherID)
			})

			if errLoad := manager.Load(t.Context()); errLoad != nil {
				t.Fatalf("initial Manager.Load() error = %v", errLoad)
			}
			auth1, ok1 := manager.GetByID(targetID)
			if !ok1 || auth1 == nil || auth1.RegistrationEpoch != 1 || auth1.AntigravityEnumRegistrationID() == 0 {
				t.Fatalf("initial target auth = (%+v, %v), want epoch=1 and non-zero registration ID", auth1, ok1)
			}

			staleMeta := &coreauth.AntigravityAICodeCatalogMetadata{
				Experiences: map[string]string{"gemini-3-flash": "exp-gc-reload"},
				SurfaceConfig: &coreauth.AntigravityAICodeSurfaceConfig{
					AgentExperiences: &coreauth.AntigravityAICodeExperienceGroup{
						ExperienceNames:   []string{"exp-gc-reload"},
						DefaultExperience: "exp-gc-reload",
					},
				},
				UserTier:         "g1-pro-tier",
				UserTierEndpoint: "https://daily-cloudcode-pa.sandbox.googleapis.com",
				ExperimentFlags: map[string]bool{
					coreauth.AntigravityAICodeFlagUseJetskiEndpoint:  true,
					coreauth.AntigravityAICodeFlagUsePreprodEndpoint: true,
				},
				FlagsLoaded: true,
			}
			if !manager.StoreAntigravityModelCatalogFull(
				t.Context(),
				auth1,
				map[string]string{"gemini-3-flash": "MODEL_PLACEHOLDER_M18"},
				nil,
				nil,
				nil,
				nil,
				staleMeta,
			) {
				t.Fatal("StoreAntigravityModelCatalogFull() = false")
			}

			baseline := coreauth.SelectAntigravityModel(t.Context(), auth1, "gemini-3-flash", "", nil)
			if baseline.Enum != "MODEL_PLACEHOLDER_M18" || baseline.AICodeUserTier != "g1-pro-tier" || !baseline.AICodeJetskiEnabled {
				t.Fatalf("baseline selection = %+v, want MODEL_PLACEHOLDER_M18 with stale AICode metadata", baseline)
			}

			// Arm pendingKVClearAICodeForce + suppression at epoch 1.
			antigravityCapabilityMu.Lock()
			svc.setAntigravityPublishedSnapshotLocked(targetID, antigravityPublishedSnapshotRef{
				pendingKVClear:               true,
				pendingKVClearForce:          true,
				pendingKVClearAICodeForce:    true,
				pendingKVClearCacheKey:       svc.antigravityCapabilityKey(auth1),
				pendingKVClearRouteFP:        svc.antigravitySnapshotRouteFingerprint(auth1),
				pendingKVClearRegistration:   auth1.RegistrationEpoch,
				pendingKVClearRegistrationID: auth1.AntigravityEnumRegistrationID(),
				pendingKVClearGeneration:     auth1.Generation,
			})
			antigravityCapabilityMu.Unlock()

			// Reload in place via Manager.Load: epoch advances 1 -> 2 while snapshot identity stays preserved.
			if errReload := manager.Load(t.Context()); errReload != nil {
				t.Fatalf("in-place reload Manager.Load() error = %v", errReload)
			}
			auth2, ok2 := manager.GetByID(targetID)
			if !ok2 || auth2 == nil || auth2.RegistrationEpoch != 2 {
				t.Fatalf("reloaded target auth2 = (%+v, %v), want epoch=2", auth2, ok2)
			}
			if auth2.AntigravityEnumRegistrationID() != auth1.AntigravityEnumRegistrationID() {
				t.Fatalf("in-place reload changed AntigravityEnumRegistrationID: got %d, want %d", auth2.AntigravityEnumRegistrationID(), auth1.AntigravityEnumRegistrationID())
			}
			assertSuppressed := func(label string, target *coreauth.Auth) {
				t.Helper()
				sel := coreauth.SelectAntigravityModel(t.Context(), target, "gemini-3-flash", "", nil)
				if sel.Enum != "MODEL_PLACEHOLDER_M18" {
					t.Fatalf("%s: SelectAntigravityModel Enum = %q, want MODEL_PLACEHOLDER_M18", label, sel.Enum)
				}
				if sel.AICodeUserTier != "" ||
					sel.AICodeJetskiEnabled ||
					sel.AICodePreprodEnabled ||
					sel.AICodeFlagsLoaded ||
					len(sel.AICodeExperimentFlags) > 0 ||
					sel.AICodeSurfaceConfig != nil ||
					sel.AICodeExperience != "" {
					t.Fatalf("%s: SelectAntigravityModel leaked stale AICode metadata: %+v", label, sel)
				}
			}

			if !svc.hasPendingAICodeKVClear(auth1) {
				t.Fatal("hasPendingAICodeKVClear(auth1) = false before GC, want true for in-flight epoch-1 auth")
			}
			if !svc.hasPendingAICodeKVClear(auth2) {
				t.Fatal("hasPendingAICodeKVClear(auth2) = false before GC, want true for preserved snapshot identity")
			}
			assertSuppressed("after reload 1->2 before GC (in-flight auth1)", auth1)
			assertSuppressed("after reload 1->2 before GC (reloaded auth2)", auth2)

			// Trigger service snapshot GC via another credential's capability probe.
			otherAuth, okOther := manager.GetByID(otherID)
			if !okOther || otherAuth == nil {
				t.Fatalf("other auth missing after reload: (%+v, %v)", otherAuth, okOther)
			}
			svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), otherAuth)

			// Verify pendingKVClearAICodeForce advanced to epoch 2 and stayed active
			// while retaining the full [1..2] suppression range for both in-flight
			// epoch-1 and reloaded epoch-2 Auth pointers.
			antigravityCapabilityMu.RLock()
			pubAfterGC, hasPubAfterGC := svc.antigravityPublishedSnapshotLocked(targetID)
			antigravityCapabilityMu.RUnlock()
			if !hasPubAfterGC || !pubAfterGC.pendingKVClear || !pubAfterGC.pendingKVClearForce || !pubAfterGC.pendingKVClearAICodeForce {
				t.Fatalf("service GC cleared pendingKVClear after in-place reload: (%+v, %v)", pubAfterGC, hasPubAfterGC)
			}
			if pubAfterGC.pendingKVClearRegistration != auth2.RegistrationEpoch {
				t.Fatalf("pendingKVClearRegistration after GC = %d, want %d", pubAfterGC.pendingKVClearRegistration, auth2.RegistrationEpoch)
			}
			if pubAfterGC.pendingKVClearRegistrationID != auth2.AntigravityEnumRegistrationID() {
				t.Fatalf("pendingKVClearRegistrationID after GC = %d, want %d", pubAfterGC.pendingKVClearRegistrationID, auth2.AntigravityEnumRegistrationID())
			}
			if !coreauth.IsAntigravityAICodeMetadataSuppressed(targetID) {
				t.Fatal("service GC cleared active AICode metadata suppression after in-place reload")
			}
			if !svc.hasPendingAICodeKVClear(auth1) {
				t.Fatal("hasPendingAICodeKVClear(auth1) = false after GC, want true for in-flight epoch-1 auth")
			}
			if !svc.hasPendingAICodeKVClear(auth2) {
				t.Fatal("hasPendingAICodeKVClear(auth2) = false after GC, want true")
			}

			assertSuppressed("after service GC (in-flight auth1)", auth1)
			assertSuppressed("after service GC (reloaded auth2)", auth2)

			// Completing cleanup clears the widened [1..2] suppression cleanly with no leaked tokens.
			antigravityCapabilityMu.Lock()
			pubCleared := pubAfterGC
			pubCleared.clearPendingKVClear()
			svc.setAntigravityPublishedSnapshotLocked(targetID, pubCleared)
			antigravityCapabilityMu.Unlock()
			if coreauth.IsAntigravityAICodeMetadataSuppressed(targetID) {
				t.Fatal("suppression leaked after clearing widened pendingKVClear")
			}
			if svc.hasPendingAICodeKVClear(auth1) || svc.hasPendingAICodeKVClear(auth2) {
				t.Fatal("hasPendingAICodeKVClear remained true after clearing pendingKVClear")
			}
			for label, target := range map[string]*coreauth.Auth{"auth1": auth1, "auth2": auth2} {
				restored := coreauth.SelectAntigravityModel(t.Context(), target, "gemini-3-flash", "", nil)
				if restored.Enum != "MODEL_PLACEHOLDER_M18" || restored.AICodeUserTier != "g1-pro-tier" || !restored.AICodeJetskiEnabled {
					t.Fatalf("selection after final cleanup (%s) = %+v, want restored metadata", label, restored)
				}
			}

			// Re-arm pendingKVClear at epoch 2, reload in place (2 -> 3), advance via GC,
			// verify both auth2 and auth3 remain suppressed, then verify true replacement
			// (Remove + Register) assigns a new AntigravityEnumRegistrationID so subsequent
			// service GC prunes the old pendingKVClear and suppression cleanly.
			antigravityCapabilityMu.Lock()
			svc.setAntigravityPublishedSnapshotLocked(targetID, antigravityPublishedSnapshotRef{
				pendingKVClear:               true,
				pendingKVClearForce:          true,
				pendingKVClearAICodeForce:    true,
				pendingKVClearCacheKey:       svc.antigravityCapabilityKey(auth2),
				pendingKVClearRouteFP:        svc.antigravitySnapshotRouteFingerprint(auth2),
				pendingKVClearRegistration:   auth2.RegistrationEpoch,
				pendingKVClearRegistrationID: auth2.AntigravityEnumRegistrationID(),
				pendingKVClearGeneration:     auth2.Generation,
			})
			delete(antigravityCapabilityCache, svc.antigravityCapabilityKey(otherAuth))
			antigravityCapabilityMu.Unlock()
			if errReload2 := manager.Load(t.Context()); errReload2 != nil {
				t.Fatalf("second in-place reload Manager.Load() error = %v", errReload2)
			}
			auth3, ok3 := manager.GetByID(targetID)
			if !ok3 || auth3 == nil || auth3.RegistrationEpoch != 3 || auth3.AntigravityEnumRegistrationID() != auth2.AntigravityEnumRegistrationID() {
				t.Fatalf("reloaded target auth3 = (%+v, %v), want epoch=3 and preserved registration ID %d", auth3, ok3, auth2.AntigravityEnumRegistrationID())
			}
			otherAuth, okOther = manager.GetByID(otherID)
			if !okOther || otherAuth == nil {
				t.Fatalf("other auth missing after second reload: (%+v, %v)", otherAuth, okOther)
			}
			svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), otherAuth)
			antigravityCapabilityMu.RLock()
			pubAfterGC2, hasPubAfterGC2 := svc.antigravityPublishedSnapshotLocked(targetID)
			antigravityCapabilityMu.RUnlock()
			if !hasPubAfterGC2 || !pubAfterGC2.pendingKVClear || !pubAfterGC2.pendingKVClearAICodeForce || pubAfterGC2.pendingKVClearRegistration != auth3.RegistrationEpoch {
				t.Fatalf("second service GC snapshot = (%+v, %v), want pendingKVClearAICodeForce at epoch %d", pubAfterGC2, hasPubAfterGC2, auth3.RegistrationEpoch)
			}
			assertSuppressed("after second service GC (in-flight auth2)", auth2)
			assertSuppressed("after second service GC (reloaded auth3)", auth3)

			// True replacement (Remove + Register) assigns a new AntigravityEnumRegistrationID,
			// so subsequent service GC must prune the old pendingKVClear cleanly.
			manager.Remove(t.Context(), targetID)
			authReplaced, errReg := manager.Register(t.Context(), &coreauth.Auth{
				ID:         targetID,
				Provider:   "antigravity",
				Attributes: map[string]string{"base_url": ccpaSrv.URL},
				Metadata: map[string]any{
					"refresh_token": "rt-gc-target-replaced-" + mode,
					"access_token":  "token-gc-target-replaced-" + mode,
					"project_id":    "project-gc-target-" + mode,
				},
			})
			if errReg != nil {
				t.Fatalf("Register(replacement) error = %v", errReg)
			}
			if authReplaced.AntigravityEnumRegistrationID() == 0 || authReplaced.AntigravityEnumRegistrationID() == auth2.AntigravityEnumRegistrationID() {
				t.Fatalf("replacement AntigravityEnumRegistrationID = %d, want non-zero != %d", authReplaced.AntigravityEnumRegistrationID(), auth2.AntigravityEnumRegistrationID())
			}

			// Force another GC sweep via a fresh cache miss on the other credential.
			antigravityCapabilityMu.Lock()
			delete(antigravityCapabilityCache, svc.antigravityCapabilityKey(otherAuth))
			antigravityCapabilityMu.Unlock()
			svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), otherAuth)

			antigravityCapabilityMu.RLock()
			pubAfterReplace, hasPubAfterReplace := svc.antigravityPublishedSnapshotLocked(targetID)
			antigravityCapabilityMu.RUnlock()
			if hasPubAfterReplace && (pubAfterReplace.pendingKVClear || pubAfterReplace.pendingKVClearAICodeForce) {
				t.Fatalf("service GC failed to prune pendingKVClear after true replacement: (%+v, %v)", pubAfterReplace, hasPubAfterReplace)
			}
			if coreauth.IsAntigravityAICodeMetadataSuppressed(targetID) {
				t.Fatal("suppression leaked after true replacement and GC")
			}
			if svc.hasPendingAICodeKVClear(authReplaced) {
				t.Fatal("hasPendingAICodeKVClear(authReplaced) = true after true replacement, want false")
			}
		})
	}
}

func TestAcquireAntigravityAICodeAccessTokenHardeningAndFetchConfig401Retry(t *testing.T) {
	t.Run("sets_antigravity_user_agent_and_computes_pre_RTT_expiry_with_1h_cooldown", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(resetAntigravityAICodeProbeCaches)

		if antigravityAICodeScopeCooldown != time.Hour {
			t.Fatalf("antigravityAICodeScopeCooldown = %v, want 1h", antigravityAICodeScopeCooldown)
		}
		if antigravityAICodeScopeCooldown != antigravity.AICodeScopeMissingCooldown {
			t.Fatalf("antigravityAICodeScopeCooldown = %v, want %v", antigravityAICodeScopeCooldown, antigravity.AICodeScopeMissingCooldown)
		}

		baseTime := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
		var clockMu sync.Mutex
		currentNow := baseTime
		origNow := antigravityNowFunc
		antigravityNowFunc = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return currentNow
		}
		t.Cleanup(func() { antigravityNowFunc = origNow })

		var gotUA atomic.Value
		var expiresInSec atomic.Int64
		expiresInSec.Store(3600)
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotUA.Store(r.Header.Get("User-Agent"))
			clockMu.Lock()
			currentNow = currentNow.Add(40 * time.Second)
			clockMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"ua-pre-rtt-tok","expires_in":%d,"scope":"https://www.googleapis.com/auth/aicode"}`, expiresInSec.Load())
		}))
		t.Cleanup(tokenSrv.Close)

		origEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origEP })

		auth := antigravityTestAuth("probe-ua-prertt", "https://daily-cloudcode-pa.googleapis.com")
		auth.Metadata["refresh_token"] = "rt-ua-prertt"
		credKey := antigravityAICodeProbeCredentialKey(auth, "rt-ua-prertt")

		tok, status, errTok := acquireAntigravityAICodeAccessToken(t.Context(), credKey, "rt-ua-prertt", "direct")
		if errTok != nil || status != sdkauth.AntigravityProbeStatusSuccess || tok != "ua-pre-rtt-tok" {
			t.Fatalf("acquireAntigravityAICodeAccessToken() = (%q, %v, %v), want (ua-pre-rtt-tok, Success, nil)", tok, status, errTok)
		}
		sawUA, _ := gotUA.Load().(string)
		wantUA := misc.AntigravityUserAgent()
		if sawUA != wantUA || sawUA == "" || strings.Contains(sawUA, "Go-http-client") {
			t.Fatalf("User-Agent = %q, want %q (never Go-http-client/1.1)", sawUA, wantUA)
		}
		antigravityAICodeTokenCacheMu.Lock()
		entry, ok := antigravityAICodeTokenCache.Get(credKey)
		antigravityAICodeTokenCacheMu.Unlock()
		if !ok {
			t.Fatal("expected cached aicode probe token")
		}
		wantExpiry := baseTime.Add(time.Hour)
		if !entry.expiresAt.Equal(wantExpiry) {
			t.Fatalf("cached expiresAt = %v, want pre-RTT %v", entry.expiresAt, wantExpiry)
		}

		// Oversized expires_in (>24h) must be capped at 24h from pre-RTT reqStart.
		expiresInSec.Store(48 * 60 * 60)
		clockMu.Lock()
		capReqStart := currentNow
		clockMu.Unlock()
		authCap := antigravityTestAuth("probe-ua-24h-cap", "https://daily-cloudcode-pa.googleapis.com")
		authCap.Metadata["refresh_token"] = "rt-ua-24h-cap"
		capCredKey := antigravityAICodeProbeCredentialKey(authCap, "rt-ua-24h-cap")
		tokCap, statusCap, errCap := acquireAntigravityAICodeAccessToken(t.Context(), capCredKey, "rt-ua-24h-cap", "direct")
		if errCap != nil || statusCap != sdkauth.AntigravityProbeStatusSuccess || tokCap != "ua-pre-rtt-tok" {
			t.Fatalf("acquireAntigravityAICodeAccessToken(48h) = (%q, %v, %v), want (ua-pre-rtt-tok, Success, nil)", tokCap, statusCap, errCap)
		}
		antigravityAICodeTokenCacheMu.Lock()
		capEntry, okCap := antigravityAICodeTokenCache.Get(capCredKey)
		antigravityAICodeTokenCacheMu.Unlock()
		if !okCap {
			t.Fatal("expected cached aicode probe token for 24h cap test")
		}
		wantCapExpiry := capReqStart.Add(24 * time.Hour)
		if !capEntry.expiresAt.Equal(wantCapExpiry) {
			t.Fatalf("capped expiresAt = %v, want pre-RTT 24h cap %v", capEntry.expiresAt, wantCapExpiry)
		}

		// The mock exchange advances the clock by 40s, consuming this token's entire lifetime.
		expiresInSec.Store(40)
		expiredAuth := antigravityTestAuth("probe-already-expired", "https://daily-cloudcode-pa.googleapis.com")
		expiredAuth.Metadata["refresh_token"] = "rt-already-expired"
		expiredKey := antigravityAICodeProbeCredentialKey(expiredAuth, "rt-already-expired")
		if token, status, errExpired := acquireAntigravityAICodeAccessToken(t.Context(), expiredKey, "rt-already-expired", "direct"); token != "" || status != sdkauth.AntigravityProbeStatusAuthError || errExpired == nil {
			t.Fatalf("expired exchange returned token=%v, status=%v, error=%v", token != "", status, errExpired)
		}
		antigravityAICodeTokenCacheMu.Lock()
		_, cachedExpired := antigravityAICodeTokenCache.Get(expiredKey)
		antigravityAICodeTokenCacheMu.Unlock()
		if cachedExpired {
			t.Fatal("expired exchange populated the probe cache")
		}
	})

	t.Run("classifies_400_terminal_oauth_errors_as_auth_error_without_scope_cooldown", func(t *testing.T) {
		for _, oauthErr := range []string{"invalid_rapt", "invalid_client", "unauthorized_client"} {
			t.Run(oauthErr, func(t *testing.T) {
				resetAntigravityAICodeProbeCaches()
				t.Cleanup(resetAntigravityAICodeProbeCaches)

				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprintf(w, `{"error":%q,"error_description":"revoked or unauthorized"}`, oauthErr)
				}))
				t.Cleanup(tokenSrv.Close)

				origEP := antigravityAICodeTokenEndpoint
				antigravityAICodeTokenEndpoint = tokenSrv.URL
				t.Cleanup(func() { antigravityAICodeTokenEndpoint = origEP })

				auth := antigravityTestAuth("probe-oauth-err-"+oauthErr, "https://daily-cloudcode-pa.googleapis.com")
				rt := "rt-oauth-err-" + oauthErr
				auth.Metadata["refresh_token"] = rt
				credKey := antigravityAICodeProbeCredentialKey(auth, rt)

				_, status, errTok := acquireAntigravityAICodeAccessToken(t.Context(), credKey, rt, "direct")
				if errTok == nil || status != sdkauth.AntigravityProbeStatusAuthError {
					t.Fatalf("acquireAntigravityAICodeAccessToken(%s) = (%v, %v), want (AuthError, err)", oauthErr, status, errTok)
				}
				if helps.IsAntigravityAICodeScopeCooldown(credKey, antigravityNowFunc()) {
					t.Fatalf("%s must NOT activate scope cooldown", oauthErr)
				}
			})
		}
	})

	t.Run("singleflight_caller_cancel_does_not_abort_waiting_peer", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(resetAntigravityAICodeProbeCaches)

		origHook := antigravityAICodeTokenFlightRegisteredHook
		t.Cleanup(func() { antigravityAICodeTokenFlightRegisteredHook = origHook })
		var regCount atomic.Int32
		callerBJoined := make(chan struct{})
		antigravityAICodeTokenFlightRegisteredHook = func(_ string) {
			if regCount.Add(1) == 2 {
				close(callerBJoined)
			}
		}

		var tokenHits atomic.Int32
		exchangeStarted := make(chan struct{})
		releaseExchange := make(chan struct{})
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenHits.Add(1)
			close(exchangeStarted)
			<-releaseExchange
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"sf-shared-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		origEP := antigravityAICodeTokenEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		t.Cleanup(func() { antigravityAICodeTokenEndpoint = origEP })

		auth := antigravityTestAuth("probe-sf-cancel", "https://daily-cloudcode-pa.googleapis.com")
		rt := "rt-sf-cancel"
		auth.Metadata["refresh_token"] = rt
		credKey := antigravityAICodeProbeCredentialKey(auth, rt)

		ctxA, cancelA := context.WithCancel(t.Context())
		defer cancelA()

		type callResult struct {
			tok    string
			status sdkauth.AntigravityProbeStatus
			err    error
		}
		resACh := make(chan callResult, 1)
		resBCh := make(chan callResult, 1)

		go func() {
			tok, st, errTok := acquireAntigravityAICodeAccessToken(ctxA, credKey, rt, "direct")
			resACh <- callResult{tok: tok, status: st, err: errTok}
		}()

		<-exchangeStarted

		// Caller B joins the active singleflight before Caller A cancels.
		go func() {
			tok, st, errTok := acquireAntigravityAICodeAccessToken(t.Context(), credKey, rt, "direct")
			resBCh <- callResult{tok: tok, status: st, err: errTok}
		}()

		<-callerBJoined
		cancelA()
		resA := <-resACh
		if !errors.Is(resA.err, context.Canceled) {
			t.Fatalf("Caller A err = %v, want context.Canceled", resA.err)
		}

		close(releaseExchange)
		resB := <-resBCh
		if resB.err != nil || resB.status != sdkauth.AntigravityProbeStatusSuccess || resB.tok != "sf-shared-tok" {
			t.Fatalf("Caller B = (%q, %v, %v), want (sf-shared-tok, Success, nil)", resB.tok, resB.status, resB.err)
		}
		if got := tokenHits.Load(); got != 1 {
			t.Fatalf("tokenHits = %d, want 1", got)
		}
	})

	const validConfigJSON = `{
		"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-retry-1"]}},
		"experimentConfig": {"experimentFlags": [{"name": "use-aicode-fetch-licenses", "boolValue": false}]},
		"availableExperiences": [{"name": "exp-retry-1", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
	}`

	t.Run("fetchConfig_401_evicts_stale_token_and_retries_once_success", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(resetAntigravityAICodeProbeCaches)

		var (
			tokenHits  atomic.Int32
			configHits atomic.Int32
			mu         sync.Mutex
			seenAuth   []string
		)
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := tokenHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"fresh-fetchcfg-ok-%d","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`, n)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			call := configHits.Add(1)
			mu.Lock()
			seenAuth = append(seenAuth, r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if call == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprint(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
				return
			}
			_, _ = fmt.Fprint(w, validConfigJSON)
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		svc := &Service{cfg: &config.Config{}}
		auth := antigravityTestAuth("probe-fetchcfg-401-ok", "https://daily-cloudcode-pa.googleapis.com")
		rt := "rt-fetchcfg-401-ok"
		auth.Metadata["refresh_token"] = rt
		credKey := antigravityAICodeProbeCredentialKey(auth, rt)

		antigravityAICodeTokenCacheMu.Lock()
		antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
			accessToken: "stale-fetchcfg-ok-0",
			expiresAt:   antigravityNowFunc().Add(time.Hour),
		})
		antigravityAICodeTokenCacheMu.Unlock()

		cfgResp, _, _, outcome, _ := svc.probeAntigravityAICodeControlPlane(
			t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeAuto, "direct", misc.AntigravityUserAgent(),
		)
		if outcome != antigravityAICodeProbeSuccess || cfgResp == nil {
			t.Fatalf("401 retry probe outcome = (%v, %v), want Success with non-nil cfgResp", outcome, cfgResp)
		}
		if configHits.Load() != 2 || tokenHits.Load() != 1 {
			t.Fatalf("hits config=%d token=%d, want 2/1", configHits.Load(), tokenHits.Load())
		}
		mu.Lock()
		gotHeaders := append([]string(nil), seenAuth...)
		mu.Unlock()
		if len(gotHeaders) != 2 || gotHeaders[0] != "Bearer stale-fetchcfg-ok-0" || gotHeaders[1] != "Bearer fresh-fetchcfg-ok-1" {
			t.Fatalf("seenAuth = %v, want [Bearer stale-fetchcfg-ok-0 Bearer fresh-fetchcfg-ok-1]", gotHeaders)
		}
	})

	t.Run("fetchConfig_double_401_with_distinct_refreshed_token_bounds_retry_and_returns_auth_error", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(resetAntigravityAICodeProbeCaches)

		var (
			tokenHits  atomic.Int32
			configHits atomic.Int32
			mu         sync.Mutex
			seenAuth   []string
		)
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := tokenHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"distinct-double-401-tok-%d","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`, n)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			configHits.Add(1)
			mu.Lock()
			seenAuth = append(seenAuth, r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		svc := &Service{cfg: &config.Config{}}
		auth := antigravityTestAuth("probe-fetchcfg-double-401", "https://daily-cloudcode-pa.googleapis.com")
		rt := "rt-fetchcfg-double-401"
		auth.Metadata["refresh_token"] = rt
		credKey := antigravityAICodeProbeCredentialKey(auth, rt)

		antigravityAICodeTokenCacheMu.Lock()
		antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
			accessToken: "seeded-double-401-tok-0",
			expiresAt:   antigravityNowFunc().Add(time.Hour),
		})
		antigravityAICodeTokenCacheMu.Unlock()

		_, _, _, outcome, _ := svc.probeAntigravityAICodeControlPlane(
			t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeAuto, "direct", misc.AntigravityUserAgent(),
		)
		if outcome != antigravityAICodeProbeAuthError {
			t.Fatalf("persistent double 401 outcome = %v, want AuthError", outcome)
		}
		if configHits.Load() != 2 || tokenHits.Load() != 1 {
			t.Fatalf("persistent double 401 hits config=%d token=%d, want 2/1", configHits.Load(), tokenHits.Load())
		}
		mu.Lock()
		gotHeaders := append([]string(nil), seenAuth...)
		mu.Unlock()
		if len(gotHeaders) != 2 || gotHeaders[0] != "Bearer seeded-double-401-tok-0" || gotHeaders[1] != "Bearer distinct-double-401-tok-1" {
			t.Fatalf("seenAuth = %v, want [Bearer seeded-double-401-tok-0 Bearer distinct-double-401-tok-1]", gotHeaders)
		}
		if _, stillCached := getFreshAntigravityAICodeToken(credKey, antigravityNowFunc()); stillCached {
			t.Fatal("persistent double 401 failed to evict rejected token from cache")
		}
	})

	t.Run("fetchConfig_401_identical_reminted_token_skips_second_call_and_returns_auth_error", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(resetAntigravityAICodeProbeCaches)

		var tokenHits, configHits atomic.Int32
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"identical-rejected-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			configHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		svc := &Service{cfg: &config.Config{}}
		auth := antigravityTestAuth("probe-fetchcfg-same-tok", "https://daily-cloudcode-pa.googleapis.com")
		rt := "rt-fetchcfg-same-tok"
		auth.Metadata["refresh_token"] = rt
		credKey := antigravityAICodeProbeCredentialKey(auth, rt)

		antigravityAICodeTokenCacheMu.Lock()
		antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
			accessToken: "identical-rejected-tok",
			expiresAt:   antigravityNowFunc().Add(time.Hour),
		})
		antigravityAICodeTokenCacheMu.Unlock()

		_, _, _, outcome, _ := svc.probeAntigravityAICodeControlPlane(
			t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeAuto, "direct", misc.AntigravityUserAgent(),
		)
		if outcome != antigravityAICodeProbeAuthError {
			t.Fatalf("unchanged-token 401 outcome = %v, want AuthError", outcome)
		}
		if configHits.Load() != 1 || tokenHits.Load() != 1 {
			t.Fatalf("unchanged-token 401 hits config=%d token=%d, want 1/1", configHits.Load(), tokenHits.Load())
		}
		if _, stillCached := getFreshAntigravityAICodeToken(credKey, antigravityNowFunc()); stillCached {
			t.Fatal("unchanged-token 401 left rejected token cached")
		}
	})

	t.Run("control_plane_preserves_auth_error_while_keeping_5xx_transient", func(t *testing.T) {
		// Subcase 1: Initial /token 400 invalid_grant -> AuthError at both control-plane
		// and probeAntigravityModelCapabilityHints entry points.
		t.Run("initial_mint_invalid_grant_returns_auth_error", func(t *testing.T) {
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(resetAntigravityAICodeProbeCaches)

			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprint(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
			}))
			t.Cleanup(tokenSrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

			svc := &Service{cfg: &config.Config{}}
			auth := antigravityTestAuth("probe-init-auth-err", "https://daily-cloudcode-pa.googleapis.com")
			auth.Metadata["refresh_token"] = "rt-init-auth-err"

			_, _, _, outcome, _ := svc.probeAntigravityAICodeControlPlane(
				t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeV1Alpha, "direct", misc.AntigravityUserAgent(),
			)
			if outcome != antigravityAICodeProbeAuthError {
				t.Fatalf("initial invalid_grant outcome = %v, want AuthError", outcome)
			}

			v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = fmt.Fprint(w, `{"error":{"code":503,"status":"UNAVAILABLE"}}`)
			}))
			t.Cleanup(v1internalSrv.Close)

			probeRes := svc.probeAntigravityModelCapabilityHints(
				t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeV1Alpha,
				[]string{v1internalSrv.URL}, "direct", "broad-tok", misc.AntigravityUserAgent(), "ck-init-auth", "rf-1", "srf-1",
			)
			if probeRes.status != antigravityProbeStatusForbidden || !probeRes.hints.strictAICodeDenial || probeRes.broadBearerAuthError {
				t.Fatalf("invalid grant did not fail closed: %+v", probeRes)
			}
		})

		// Subcase 2: Post-401 re-mint returning 400 invalid_grant preserves AuthError
		// without retrying fetchConfig a second time.
		t.Run("post_401_remint_invalid_grant_returns_auth_error", func(t *testing.T) {
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(resetAntigravityAICodeProbeCaches)

			var tokenHits, configHits atomic.Int32
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tokenHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprint(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
			}))
			t.Cleanup(tokenSrv.Close)

			aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				configHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprint(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
			}))
			t.Cleanup(aicodeSrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			origProdEP := antigravityAICodeProdEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			antigravityAICodeProdEndpoint = aicodeSrv.URL
			t.Cleanup(func() {
				antigravityAICodeTokenEndpoint = origTokenEP
				antigravityAICodeProdEndpoint = origProdEP
			})

			svc := &Service{cfg: &config.Config{}}
			auth := antigravityTestAuth("probe-remint-auth-err", "https://daily-cloudcode-pa.googleapis.com")
			rt := "rt-remint-auth-err"
			auth.Metadata["refresh_token"] = rt
			credKey := antigravityAICodeProbeCredentialKey(auth, rt)
			antigravityAICodeTokenCacheMu.Lock()
			antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
				accessToken: "seeded-remint-stale",
				expiresAt:   antigravityNowFunc().Add(time.Hour),
			})
			antigravityAICodeTokenCacheMu.Unlock()

			_, _, _, outcome, _ := svc.probeAntigravityAICodeControlPlane(
				t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeAuto, "direct", misc.AntigravityUserAgent(),
			)
			if outcome != antigravityAICodeProbeAuthError {
				t.Fatalf("post-401 invalid_grant outcome = %v, want AuthError", outcome)
			}
			if configHits.Load() != 1 || tokenHits.Load() != 1 {
				t.Fatalf("hits config=%d token=%d, want 1/1", configHits.Load(), tokenHits.Load())
			}
		})

		// Subcase 3: Real 5xx on initial mint or post-401 re-mint stays TransientError.
		t.Run("5xx_token_errors_remain_transient", func(t *testing.T) {
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(resetAntigravityAICodeProbeCaches)

			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = fmt.Fprint(w, `{"error":"temporarily_unavailable"}`)
			}))
			t.Cleanup(tokenSrv.Close)

			aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprint(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
			}))
			t.Cleanup(aicodeSrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			origProdEP := antigravityAICodeProdEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			antigravityAICodeProdEndpoint = aicodeSrv.URL
			t.Cleanup(func() {
				antigravityAICodeTokenEndpoint = origTokenEP
				antigravityAICodeProdEndpoint = origProdEP
			})

			svc := &Service{cfg: &config.Config{}}
			authInit := antigravityTestAuth("probe-init-503", "https://daily-cloudcode-pa.googleapis.com")
			authInit.Metadata["refresh_token"] = "rt-init-503"
			_, _, _, outInit, _ := svc.probeAntigravityAICodeControlPlane(
				t.Context(), authInit, svc.cfg, internalconfig.AntigravityAICodeEndpointModeAuto, "direct", misc.AntigravityUserAgent(),
			)
			if outInit != antigravityAICodeProbeTransientError {
				t.Fatalf("initial 503 outcome = %v, want TransientError", outInit)
			}

			authRemint := antigravityTestAuth("probe-remint-503", "https://daily-cloudcode-pa.googleapis.com")
			rtRemint := "rt-remint-503"
			authRemint.Metadata["refresh_token"] = rtRemint
			credKey := antigravityAICodeProbeCredentialKey(authRemint, rtRemint)
			antigravityAICodeTokenCacheMu.Lock()
			antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
				accessToken: "seeded-503-stale",
				expiresAt:   antigravityNowFunc().Add(time.Hour),
			})
			antigravityAICodeTokenCacheMu.Unlock()
			_, _, _, outRemint, _ := svc.probeAntigravityAICodeControlPlane(
				t.Context(), authRemint, svc.cfg, internalconfig.AntigravityAICodeEndpointModeAuto, "direct", misc.AntigravityUserAgent(),
			)
			if outRemint != antigravityAICodeProbeAuthError {
				t.Fatalf("post-401 503 re-mint outcome = %v, want AuthError from the unresolved rejection", outRemint)
			}
		})
	})

	t.Run("sdk_new06_tight_status_gating_prevents_spurious_1h_cooldown", func(t *testing.T) {
		cases := []struct {
			name         string
			status       int
			body         string
			wantCooldown bool
		}{
			{
				name:         "http_400_invalid_argument_unstructured_scope_text_no_cooldown",
				status:       http.StatusBadRequest,
				body:         `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"request mentioned ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				wantCooldown: false,
			},
			{
				name:         "http_403_oauth_invalid_scope_no_cooldown",
				status:       http.StatusForbidden,
				body:         `{"error":"invalid_scope"}`,
				wantCooldown: false,
			},
			{
				name:         "http_400_structured_errorinfo_scope_sets_cooldown",
				status:       http.StatusBadRequest,
				body:         `{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantCooldown: true,
			},
		}

		for _, tc := range cases {
			t.Run("token_exchange_"+tc.name, func(t *testing.T) {
				resetAntigravityAICodeProbeCaches()
				t.Cleanup(resetAntigravityAICodeProbeCaches)

				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprint(w, tc.body)
				}))
				t.Cleanup(tokenSrv.Close)

				origTokenEP := antigravityAICodeTokenEndpoint
				antigravityAICodeTokenEndpoint = tokenSrv.URL
				t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

				auth := antigravityTestAuth("probe-new06-tok-"+tc.name, "https://daily-cloudcode-pa.googleapis.com")
				rt := "rt-new06-tok-" + tc.name
				auth.Metadata["refresh_token"] = rt
				credKey := antigravityAICodeProbeCredentialKey(auth, rt)

				_, tokStatus, errTok := acquireAntigravityAICodeAccessToken(t.Context(), credKey, rt, "direct")
				if errTok == nil {
					t.Fatalf("acquireAntigravityAICodeAccessToken(%s) error = nil", tc.name)
				}
				gotScope := tokStatus == sdkauth.AntigravityProbeStatusScopeInsufficient
				if gotScope != tc.wantCooldown {
					t.Fatalf("token exchange status=%v (scope=%v), want scope=%v", tokStatus, gotScope, tc.wantCooldown)
				}
				if gotCD := helps.IsAntigravityAICodeScopeCooldown(credKey, antigravityNowFunc()); gotCD != tc.wantCooldown {
					t.Fatalf("token exchange shared cooldown = %v, want %v", gotCD, tc.wantCooldown)
				}
			})

			t.Run("fetchConfig_"+tc.name, func(t *testing.T) {
				resetAntigravityAICodeProbeCaches()
				t.Cleanup(resetAntigravityAICodeProbeCaches)

				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"access_token":"tok-new06-cfg","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
				}))
				t.Cleanup(tokenSrv.Close)

				aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprint(w, tc.body)
				}))
				t.Cleanup(aicodeSrv.Close)

				origTokenEP := antigravityAICodeTokenEndpoint
				origProdEP := antigravityAICodeProdEndpoint
				antigravityAICodeTokenEndpoint = tokenSrv.URL
				antigravityAICodeProdEndpoint = aicodeSrv.URL
				t.Cleanup(func() {
					antigravityAICodeTokenEndpoint = origTokenEP
					antigravityAICodeProdEndpoint = origProdEP
				})

				svc := &Service{cfg: &config.Config{}}
				auth := antigravityTestAuth("probe-new06-cfg-"+tc.name, "https://daily-cloudcode-pa.googleapis.com")
				rt := "rt-new06-cfg-" + tc.name
				auth.Metadata["refresh_token"] = rt
				credKey := antigravityAICodeProbeCredentialKey(auth, rt)

				_, _, _, outcome, _ := svc.probeAntigravityAICodeControlPlane(
					t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeAuto, "direct", misc.AntigravityUserAgent(),
				)
				gotScopeOutcome := outcome == antigravityAICodeProbeScopeCooldown
				if gotScopeOutcome != tc.wantCooldown {
					t.Fatalf("fetchConfig outcome=%v (scopeCooldown=%v), want %v", outcome, gotScopeOutcome, tc.wantCooldown)
				}
				if gotCD := helps.IsAntigravityAICodeScopeCooldown(credKey, antigravityNowFunc()); gotCD != tc.wantCooldown {
					t.Fatalf("fetchConfig shared cooldown = %v, want %v", gotCD, tc.wantCooldown)
				}
			})
		}
	})
}

func TestAntigravityAICodeAuthErrorClearsStaleMetadataOnPartialV1InternalHints(t *testing.T) {
	cases := []struct {
		name           string
		repeated401Cfg bool
	}{
		{name: "token_invalid_grant", repeated401Cfg: false},
		{name: "repeated_401_fetch_config", repeated401Cfg: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			resetAntigravityAICodeProbeCaches()
			t.Cleanup(func() {
				resetAntigravityCapabilityCache()
				resetAntigravityAICodeProbeCaches()
			})
			t.Setenv("USE_AICODE", "")
			t.Setenv("AICODE_ENDPOINT_URL", "")

			baseNow := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
			origNow := antigravityNowFunc
			antigravityNowFunc = func() time.Time { return baseNow }
			t.Cleanup(func() { antigravityNowFunc = origNow })

			var tokenSeq, configCalls atomic.Int32
			tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if !tc.repeated401Cfg {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprint(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
					return
				}
				n := tokenSeq.Add(1)
				_, _ = fmt.Fprintf(w, `{"access_token":"aicode-401-tok-%d","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`, n)
			}))
			t.Cleanup(tokenSrv.Close)

			aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				configCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprint(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
			}))
			t.Cleanup(aicodeSrv.Close)

			// Partial v1internal response: webSearchModelIds present, models absent (ModelIDs == nil).
			v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"webSearchModelIds":["gemini-3-flash"]}`)
			}))
			t.Cleanup(v1internalSrv.Close)

			origTokenEP := antigravityAICodeTokenEndpoint
			origProdEP := antigravityAICodeProdEndpoint
			antigravityAICodeTokenEndpoint = tokenSrv.URL
			antigravityAICodeProdEndpoint = aicodeSrv.URL
			t.Cleanup(func() {
				antigravityAICodeTokenEndpoint = origTokenEP
				antigravityAICodeProdEndpoint = origProdEP
			})

			cfg := &config.Config{}
			cfg.Antigravity.AICodeEndpointMode = internalconfig.AntigravityAICodeEndpointModeAuto
			svc := &Service{cfg: cfg}
			auth := antigravityTestAuth("partial-auth-err-"+tc.name, v1internalSrv.URL)
			auth.Metadata["refresh_token"] = "rt-partial-auth-err-" + tc.name
			auth.Metadata["expired"] = baseNow.Add(time.Hour).Format(time.RFC3339)

			cacheKey := svc.antigravityCapabilityKey(auth)
			snapRouteFP := svc.antigravitySnapshotRouteFingerprint(auth)
			routeFP := antigravityCapabilityRouteFingerprintWithAICode(auth, antigravityModelFetchProxyURLWithConfig(auth, cfg), resolveAntigravityModelUserAgent(auth), internalconfig.AntigravityAICodeEndpointModeAuto)
			seededHints := antigravityModelCapabilityHints{
				ModelIDs:                map[string]struct{}{"gemini-3-flash": {}, "gemini-2.5-pro": {}},
				WebSearchModelIDs:       map[string]struct{}{"gemini-stale-ws": {}},
				deprecatedModelReroutes: map[string]string{"gemini-legacy": "gemini-3-flash"},
				modelThinkingLevels:     map[string]string{"gemini-3-flash": "high"},
				aicodeExperiences:       map[string]string{"gemini-3-flash": "exp-stale"},
				aicodeSurfaceConfig: &sdkauth.AICodeSurfaceConfig{
					AgentExperiences: &sdkauth.AICodeExperienceGroup{
						ExperienceNames: []string{"exp-stale"},
					},
				},
				aicodeUserTier:         "g1-pro-tier",
				aicodeUserTierEndpoint: coreauth.AntigravityAICodeEndpointFingerprint(aicodeSrv.URL),
				aicodeExperimentFlags:  map[string]bool{coreauth.AntigravityAICodeFlagUseJetskiEndpoint: true},
				aicodeFlagsLoaded:      true,
				routeFingerprint:       routeFP,
				grantFingerprint:       coreauth.AntigravityAuthGrantFingerprint(auth),
			}
			antigravityCapabilityMu.Lock()
			antigravityCapabilityCache[cacheKey] = antigravityCapabilityCacheEntry{
				hints:                    seededHints.clone(),
				snapshotAICodeMeta:       buildCoreAICodeCatalogMetadata(seededHints, snapRouteFP),
				snapshotAICodeFresh:      true,
				snapshotRouteFingerprint: snapRouteFP,
				expiresAt:                time.Time{},
				lastUsed:                 baseNow,
			}
			antigravityCapabilityMu.Unlock()

			denied := svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), auth)
			wantConfigCalls := int32(0)
			if tc.repeated401Cfg {
				wantConfigCalls = 2
			}
			if configCalls.Load() != wantConfigCalls {
				t.Fatalf("fetchConfig calls = %d, want %d", configCalls.Load(), wantConfigCalls)
			}
			if denied.ModelIDs != nil || denied.hasAICodeMetadata() || !denied.strictAICodeDenial || !denied.suppressAICodeMetadata || denied.aicodeUserTierEndpoint != "" {
				t.Fatalf("auth failure did not revoke the selected catalog: %+v", denied)
			}

			// Test the partial response independently in v1internal mode, using a
			// previously verified v1internal catalog instead of the revoked catalog.
			legacy := &Service{cfg: &config.Config{}}
			legacyKey := legacy.antigravityCapabilityKey(auth)
			legacyHints := seededHints.clone()
			stripAntigravityAICodeMetadata(&legacyHints)
			legacyHints.routeFingerprint = antigravityCapabilityRouteFingerprintWithAICode(auth, antigravityModelFetchProxyURLWithConfig(auth, legacy.cfg), resolveAntigravityModelUserAgent(auth), internalconfig.AntigravityAICodeEndpointModeV1Internal)
			antigravityCapabilityMu.Lock()
			antigravityCapabilityCache[legacyKey] = antigravityCapabilityCacheEntry{hints: legacyHints, lastUsed: baseNow}
			antigravityCapabilityMu.Unlock()
			got := legacy.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), auth)
			if configCalls.Load() != wantConfigCalls || got.hasAICodeMetadata() {
				t.Fatal("independent v1internal verification consulted AICode")
			}

			// Broad v1internal catalog fields and fresh partial webSearchModelIds must be preserved.
			if _, okFlash := got.ModelIDs["gemini-3-flash"]; !okFlash {
				t.Fatalf("returned ModelIDs missing cached gemini-3-flash: %+v", got.ModelIDs)
			}
			if _, okPro := got.ModelIDs["gemini-2.5-pro"]; !okPro {
				t.Fatalf("returned ModelIDs missing cached gemini-2.5-pro: %+v", got.ModelIDs)
			}
			if _, okWS := got.WebSearchModelIDs["gemini-3-flash"]; !okWS {
				t.Fatalf("returned WebSearchModelIDs missing partial v1internal gemini-3-flash: %+v", got.WebSearchModelIDs)
			}
			if got.deprecatedModelReroutes["gemini-legacy"] != "gemini-3-flash" {
				t.Fatalf("returned deprecatedModelReroutes = %+v, want gemini-legacy->gemini-3-flash", got.deprecatedModelReroutes)
			}
			if got.modelThinkingLevels["gemini-3-flash"] != "high" {
				t.Fatalf("returned modelThinkingLevels = %+v, want gemini-3-flash=high", got.modelThinkingLevels)
			}

			// The denied auto route must still have no cached authorization.
			antigravityCapabilityMu.RLock()
			cachedEntry := antigravityCapabilityCache[cacheKey]
			antigravityCapabilityMu.RUnlock()
			if cachedEntry.hints.hasAICodeMetadata() || !cachedEntry.hints.suppressAICodeMetadata || cachedEntry.hints.aicodeUserTierEndpoint != "" {
				t.Fatalf("cached hints leaked stale AICode metadata: %+v", cachedEntry.hints)
			}
			if cachedEntry.snapshotAICodeMeta != nil && !cachedEntry.snapshotAICodeMeta.IsEmpty() {
				t.Fatalf("cached snapshotAICodeMeta not cleared: %+v", cachedEntry.snapshotAICodeMeta)
			}
			if cachedEntry.snapshotAICodeFresh {
				t.Fatal("cached snapshotAICodeFresh = true, want false")
			}
			if cachedEntry.hints.ModelIDs != nil || !cachedEntry.hints.strictAICodeDenial {
				t.Fatalf("denied route regained cached authorization: %+v", cachedEntry.hints)
			}
		})
	}
}

func TestAntigravityAICodeAuthErrorDoesNotTerminallySuppressBroadBearer(t *testing.T) {
	resetAntigravityCapabilityCache()
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(func() {
		resetAntigravityCapabilityCache()
		resetAntigravityAICodeProbeCaches()
	})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	var clockMu sync.Mutex
	currentNow := time.Date(2026, 11, 29, 17, 0, 0, 0, time.UTC)
	origNow := antigravityNowFunc
	antigravityNowFunc = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return currentNow
	}
	t.Cleanup(func() { antigravityNowFunc = origNow })

	var tokenHits, v1internalHits atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
	}))
	t.Cleanup(tokenSrv.Close)

	var v1internalStatus atomic.Int32
	v1internalStatus.Store(http.StatusServiceUnavailable)
	v1internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v1internalHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		code := int(v1internalStatus.Load())
		if code != http.StatusOK {
			rpcStatus := "UNAVAILABLE"
			if code == http.StatusUnauthorized {
				rpcStatus = "UNAUTHENTICATED"
			}
			w.WriteHeader(code)
			_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"status":%q}}`, code, rpcStatus)
			return
		}
		_, _ = fmt.Fprint(w, `{"models":{"gemini-3-flash":{"model":"MODEL_PLACEHOLDER_M18"}},"webSearchModelIds":["gemini-3-flash"]}`)
	}))
	t.Cleanup(v1internalSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &config.Config{}
	cfg.Antigravity.AICodeEndpointMode = internalconfig.AntigravityAICodeEndpointModeAuto
	svc := &Service{cfg: cfg, coreManager: manager}

	cred := antigravityTestAuth("broad-valid-aicode-invalid-grant", v1internalSrv.URL)
	cred.Status = coreauth.StatusActive
	cred.Metadata["refresh_token"] = "dead-rt-only"
	cred.Metadata["expired"] = currentNow.Add(2 * time.Hour).Format(time.RFC3339)

	registered, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	t.Cleanup(func() {
		svc.shutdownAntigravitySnapshotTracking()
		GlobalModelRegistry().UnregisterClient(registered.ID)
	})

	// Seed a cached snapshot with stale AICode metadata on the same route.
	cacheKey := svc.antigravityCapabilityKey(registered)
	snapRouteFP := svc.antigravitySnapshotRouteFingerprint(registered)
	routeFP := antigravityCapabilityRouteFingerprintWithAICode(registered, antigravityModelFetchProxyURLWithConfig(registered, cfg), resolveAntigravityModelUserAgent(registered), internalconfig.AntigravityAICodeEndpointModeAuto)
	seededHints := antigravityModelCapabilityHints{
		ModelIDs:              map[string]struct{}{"gemini-cached-broad": {}},
		aicodeUserTier:        "g1-pro-tier",
		aicodeExperiences:     map[string]string{"gemini-cached-broad": "exp-stale"},
		aicodeExperimentFlags: map[string]bool{coreauth.AntigravityAICodeFlagUseJetskiEndpoint: true},
		aicodeFlagsLoaded:     true,
		routeFingerprint:      routeFP,
		grantFingerprint:      coreauth.AntigravityAuthGrantFingerprint(registered),
	}
	antigravityCapabilityMu.Lock()
	antigravityCapabilityCache[cacheKey] = antigravityCapabilityCacheEntry{
		hints:                    seededHints.clone(),
		snapshotAICodeMeta:       buildCoreAICodeCatalogMetadata(seededHints, snapRouteFP),
		snapshotAICodeFresh:      true,
		snapshotRouteFingerprint: snapRouteFP,
		expiresAt:                time.Time{},
		lastUsed:                 currentNow,
	}
	antigravityCapabilityMu.Unlock()

	// Phase 1: v1internal returns 503 while AICode /token returns 400 invalid_grant.
	got1 := svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), registered)
	if v1internalHits.Load() != 1 || tokenHits.Load() != 1 {
		t.Fatalf("Phase 1 hits v1internal=%d token=%d, want 1/1", v1internalHits.Load(), tokenHits.Load())
	}
	if got1.hasAICodeMetadata() || !got1.suppressAICodeMetadata || !got1.strictAICodeDenial {
		t.Fatalf("Phase 1 did not strip/suppress stale AICode metadata: %+v", got1)
	}
	if got1.ModelIDs != nil {
		t.Fatalf("Phase 1 retained a catalog on a denied route: %+v", got1.ModelIDs)
	}
	if isAntigravityTokenTerminallySuppressed(registered) {
		t.Fatal("Phase 1 terminally suppressed valid broad bearer on AICode-only invalid_grant + v1internal 503")
	}
	if shouldSkipAntigravityModelProbe(registered, currentNow) {
		t.Fatal("Phase 1 caused shouldSkipAntigravityModelProbe=true for valid broad bearer")
	}

	broadToken, _ := registered.Metadata["access_token"].(string)
	termKey := antigravityTerminalAuthFailureKey(registered, broadToken)
	antigravityCapabilityMu.RLock()
	_, hasTerminal := antigravityAuthFailureCache[termKey]
	routeState, hasRoute := antigravityAuthFailureCache[cacheKey]
	antigravityCapabilityMu.RUnlock()
	if hasTerminal {
		t.Fatalf("Phase 1 wrote cross-route terminal suppression entry %q for valid broad bearer", termKey)
	}
	if !hasRoute || routeState.terminal {
		t.Fatalf("Phase 1 route failure state = (%+v, %v), want non-terminal denial backoff", routeState, hasRoute)
	}
	delay := routeState.nextRetry.Sub(currentNow)
	if delay < 5*time.Minute || delay > 10*time.Minute {
		t.Fatalf("Phase 1 denial backoff = %s, want [5m, 10m]", delay)
	}

	// Phase 2: A healthy broad bearer remains valid for independent v1internal
	// probes, not as an alternate route for the denied auto request.
	v1internalStatus.Store(http.StatusOK)
	clockMu.Lock()
	currentNow = currentNow.Add(3 * time.Minute)
	clockMu.Unlock()

	if blocked := svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), registered); !blocked.strictAICodeDenial || v1internalHits.Load() != 1 || tokenHits.Load() != 1 {
		t.Fatal("denied auto route retried during backoff")
	}
	legacy := &Service{cfg: &config.Config{}, coreManager: manager}
	got2 := legacy.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), registered)
	if tokenHits.Load() != 1 {
		t.Fatal("independent v1internal verification attempted a token exchange")
	}
	if v1internalHits.Load() != 2 {
		t.Fatalf("Phase 2 v1internal hits = %d, want 2 (broad bearer must recover once 503 clears)", v1internalHits.Load())
	}
	if _, okFlash := got2.ModelIDs["gemini-3-flash"]; !okFlash {
		t.Fatalf("Phase 2 ModelIDs = %+v, want recovered gemini-3-flash", got2.ModelIDs)
	}
	if _, okWS := got2.WebSearchModelIDs["gemini-3-flash"]; !okWS {
		t.Fatalf("Phase 2 WebSearchModelIDs = %+v, want recovered gemini-3-flash", got2.WebSearchModelIDs)
	}
	if got2.hasAICodeMetadata() {
		t.Fatalf("Phase 2 leaked stale AICode metadata: %+v", got2)
	}
	if isAntigravityTokenTerminallySuppressed(registered) {
		t.Fatal("Phase 2 unexpectedly marked broad bearer terminally suppressed")
	}

	// Phase 3 (control): genuine v1internal 401 on the broad bearer with rejected refresh grant
	// must STILL write cross-route terminal suppression.
	v1internalStatus.Store(http.StatusUnauthorized)
	broad401Cred := antigravityTestAuth("broad-401-terminal-control", v1internalSrv.URL)
	broad401Cred.Status = coreauth.StatusActive
	broad401Cred.RequiresSignIn = true
	broad401Cred.RejectedRefreshToken = "dead-rt-broad-401"
	broad401Cred.Metadata["refresh_token"] = "dead-rt-broad-401"
	broad401Cred.Metadata["expired"] = currentNow.Add(2 * time.Hour).Format(time.RFC3339)

	registered401, errReg401 := manager.Register(t.Context(), broad401Cred)
	if errReg401 != nil {
		t.Fatalf("Register(broad401) error = %v", errReg401)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(registered401.ID) })

	svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), registered401)
	if tokenHits.Load() != 1 {
		t.Fatal("a genuine broad bearer denial tried another credential")
	}
	if !isAntigravityTokenTerminallySuppressed(registered401) {
		t.Fatal("Phase 3 control: genuine v1internal 401 with rejected refresh grant was NOT terminally suppressed")
	}
}

func TestAntigravityAICodeFetchLicenses401RefreshRetry(t *testing.T) {
	const validConfigWithLicensesJSON = `{
		"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-lic-401"]}},
		"experimentConfig": {"experimentFlags": [
			{"name": "use-aicode-fetch-licenses", "boolValue": true},
			{"name": "use-jetski-endpoint", "boolValue": true}
		]},
		"availableExperiences": [{"name": "exp-lic-401", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}]
	}`
	const validLicensesJSON = `{"licenses":[{"userTier":"g1-pro-tier","tierDisplayName":"Google AI Pro"}]}`

	t.Run("fetchLicenses_401_refreshes_token_and_retries_once_without_wiping_catalog", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(resetAntigravityAICodeProbeCaches)

		var (
			tokenHits   atomic.Int32
			configHits  atomic.Int32
			licenseHits atomic.Int32
			mu          sync.Mutex
			licenseAuth []string
		)
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := tokenHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"fresh-fetchlic-ok-%d","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`, n)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case sdkauth.AntigravityAICodeFetchConfigPath:
				configHits.Add(1)
				_, _ = fmt.Fprint(w, validConfigWithLicensesJSON)
			case sdkauth.AntigravityAICodeFetchLicensesPath:
				call := licenseHits.Add(1)
				mu.Lock()
				licenseAuth = append(licenseAuth, r.Header.Get("Authorization"))
				mu.Unlock()
				if call == 1 {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = fmt.Fprint(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
					return
				}
				_, _ = fmt.Fprint(w, validLicensesJSON)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		svc := &Service{cfg: &config.Config{}}
		auth := antigravityTestAuth("probe-fetchlic-401-ok", "https://daily-cloudcode-pa.googleapis.com")
		rt := "rt-fetchlic-401-ok"
		auth.Metadata["refresh_token"] = rt
		credKey := antigravityAICodeProbeCredentialKey(auth, rt)

		antigravityAICodeTokenCacheMu.Lock()
		antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
			accessToken: "stale-fetchlic-ok-0",
			expiresAt:   antigravityNowFunc().Add(time.Hour),
		})
		antigravityAICodeTokenCacheMu.Unlock()

		cfgResp, licResp, _, outcome, licOutcome := svc.probeAntigravityAICodeControlPlane(
			t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeV1Alpha, "direct", misc.AntigravityUserAgent(),
		)
		if outcome != antigravityAICodeProbeSuccess || licOutcome != antigravityAICodeLicenseSuccess || cfgResp == nil || licResp == nil {
			t.Fatalf("fetchLicenses 401 retry outcome = (probe=%v, lic=%v, cfg=%v, licResp=%v), want Success/Success with non-nil responses", outcome, licOutcome, cfgResp != nil, licResp != nil)
		}
		if licResp.PrimaryUserTier() != "g1-pro-tier" {
			t.Fatalf("PrimaryUserTier() = %q, want g1-pro-tier", licResp.PrimaryUserTier())
		}
		if configHits.Load() != 1 || licenseHits.Load() != 2 || tokenHits.Load() != 1 {
			t.Fatalf("hits config=%d licenses=%d token=%d, want 1/2/1", configHits.Load(), licenseHits.Load(), tokenHits.Load())
		}
		mu.Lock()
		gotHeaders := append([]string(nil), licenseAuth...)
		mu.Unlock()
		if len(gotHeaders) != 2 || gotHeaders[0] != "Bearer stale-fetchlic-ok-0" || gotHeaders[1] != "Bearer fresh-fetchlic-ok-1" {
			t.Fatalf("licenseAuth = %v, want [Bearer stale-fetchlic-ok-0 Bearer fresh-fetchlic-ok-1]", gotHeaders)
		}

		// Re-seed stale token and verify probeAntigravityModelCapabilityHints preserves catalog (no strictAICodeDenial).
		licenseHits.Store(0)
		antigravityAICodeTokenCacheMu.Lock()
		antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
			accessToken: "stale-fetchlic-ok-2",
			expiresAt:   antigravityNowFunc().Add(time.Hour),
		})
		antigravityAICodeTokenCacheMu.Unlock()

		probeRes := svc.probeAntigravityModelCapabilityHints(
			t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeV1Alpha,
			nil, "direct", "broad-tok", misc.AntigravityUserAgent(), "ck-fetchlic-401", "rf-1", "srf-1",
		)
		if probeRes.status != antigravityProbeStatusSuccess || probeRes.hints.strictAICodeDenial {
			t.Fatalf("probeAntigravityModelCapabilityHints = (status=%v, strictAICodeDenial=%v), want Success without denial", probeRes.status, probeRes.hints.strictAICodeDenial)
		}
		if probeRes.hints.aicodeUserTier != "g1-pro-tier" {
			t.Fatalf("probeRes.hints.aicodeUserTier = %q, want g1-pro-tier", probeRes.hints.aicodeUserTier)
		}
	})

	t.Run("fetchLicenses_double_401_bounds_retry_evicts_token_and_returns_auth_error", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(resetAntigravityAICodeProbeCaches)

		var (
			tokenHits   atomic.Int32
			configHits  atomic.Int32
			licenseHits atomic.Int32
			mu          sync.Mutex
			licenseAuth []string
		)
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := tokenHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"fresh-fetchlic-double-%d","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`, n)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case sdkauth.AntigravityAICodeFetchConfigPath:
				configHits.Add(1)
				_, _ = fmt.Fprint(w, validConfigWithLicensesJSON)
			case sdkauth.AntigravityAICodeFetchLicensesPath:
				licenseHits.Add(1)
				mu.Lock()
				licenseAuth = append(licenseAuth, r.Header.Get("Authorization"))
				mu.Unlock()
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprint(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		svc := &Service{cfg: &config.Config{}}
		auth := antigravityTestAuth("probe-fetchlic-double-401", "https://daily-cloudcode-pa.googleapis.com")
		rt := "rt-fetchlic-double-401"
		auth.Metadata["refresh_token"] = rt
		credKey := antigravityAICodeProbeCredentialKey(auth, rt)

		antigravityAICodeTokenCacheMu.Lock()
		antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
			accessToken: "stale-fetchlic-double-0",
			expiresAt:   antigravityNowFunc().Add(time.Hour),
		})
		antigravityAICodeTokenCacheMu.Unlock()

		_, _, _, outcome, licOutcome := svc.probeAntigravityAICodeControlPlane(
			t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeV1Alpha, "direct", misc.AntigravityUserAgent(),
		)
		if outcome != antigravityAICodeProbeAuthError || licOutcome != antigravityAICodeLicenseTransientError {
			t.Fatalf("double 401 outcome = (probe=%v, lic=%v), want AuthError/TransientError", outcome, licOutcome)
		}
		if configHits.Load() != 1 || licenseHits.Load() != 2 || tokenHits.Load() != 1 {
			t.Fatalf("hits config=%d licenses=%d token=%d, want 1/2/1", configHits.Load(), licenseHits.Load(), tokenHits.Load())
		}
		mu.Lock()
		gotHeaders := append([]string(nil), licenseAuth...)
		mu.Unlock()
		if len(gotHeaders) != 2 || gotHeaders[0] != "Bearer stale-fetchlic-double-0" || gotHeaders[1] != "Bearer fresh-fetchlic-double-1" {
			t.Fatalf("licenseAuth = %v, want [Bearer stale-fetchlic-double-0 Bearer fresh-fetchlic-double-1]", gotHeaders)
		}
		if _, stillCached := getFreshAntigravityAICodeToken(credKey, antigravityNowFunc()); stillCached {
			t.Fatal("double 401 on fetchLicenses failed to evict rejected token from cache")
		}
	})

	t.Run("fetchLicenses_401_after_fetchConfig_401_shares_single_retry_budget", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(resetAntigravityAICodeProbeCaches)

		var tokenHits, configHits, licenseHits atomic.Int32
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := tokenHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"fresh-shared-budget-%d","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`, n)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case sdkauth.AntigravityAICodeFetchConfigPath:
				if configHits.Add(1) == 1 {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = fmt.Fprint(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
					return
				}
				_, _ = fmt.Fprint(w, validConfigWithLicensesJSON)
			case sdkauth.AntigravityAICodeFetchLicensesPath:
				licenseHits.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprint(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		svc := &Service{cfg: &config.Config{}}
		auth := antigravityTestAuth("probe-shared-401-budget", "https://daily-cloudcode-pa.googleapis.com")
		rt := "rt-shared-401-budget"
		auth.Metadata["refresh_token"] = rt
		credKey := antigravityAICodeProbeCredentialKey(auth, rt)

		antigravityAICodeTokenCacheMu.Lock()
		antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
			accessToken: "stale-shared-budget-0",
			expiresAt:   antigravityNowFunc().Add(time.Hour),
		})
		antigravityAICodeTokenCacheMu.Unlock()

		_, _, _, outcome, _ := svc.probeAntigravityAICodeControlPlane(
			t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeV1Alpha, "direct", misc.AntigravityUserAgent(),
		)
		if outcome != antigravityAICodeProbeAuthError {
			t.Fatalf("shared budget 401 outcome = %v, want AuthError", outcome)
		}
		if configHits.Load() != 2 || licenseHits.Load() != 1 || tokenHits.Load() != 1 {
			t.Fatalf("hits config=%d licenses=%d token=%d, want 2/1/1", configHits.Load(), licenseHits.Load(), tokenHits.Load())
		}
		if _, stillCached := getFreshAntigravityAICodeToken(credKey, antigravityNowFunc()); stillCached {
			t.Fatal("shared budget 401 failed to evict rejected token from cache")
		}
	})

	t.Run("fetchLicenses_401_refresh_scope_insufficient_returns_scope_cooldown", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(resetAntigravityAICodeProbeCaches)

		var tokenHits, licenseHits atomic.Int32
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case sdkauth.AntigravityAICodeFetchConfigPath:
				_, _ = fmt.Fprint(w, validConfigWithLicensesJSON)
			case sdkauth.AntigravityAICodeFetchLicensesPath:
				licenseHits.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprint(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		svc := &Service{cfg: &config.Config{}}
		auth := antigravityTestAuth("probe-fetchlic-401-scope", "https://daily-cloudcode-pa.googleapis.com")
		rt := "rt-fetchlic-401-scope"
		auth.Metadata["refresh_token"] = rt
		credKey := antigravityAICodeProbeCredentialKey(auth, rt)

		antigravityAICodeTokenCacheMu.Lock()
		antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
			accessToken: "stale-fetchlic-scope-0",
			expiresAt:   antigravityNowFunc().Add(time.Hour),
		})
		antigravityAICodeTokenCacheMu.Unlock()

		_, _, _, outcome, licOutcome := svc.probeAntigravityAICodeControlPlane(
			t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeV1Alpha, "direct", misc.AntigravityUserAgent(),
		)
		if outcome != antigravityAICodeProbeScopeCooldown || licOutcome != antigravityAICodeLicenseScopeInsufficient {
			t.Fatalf("scope insufficient refresh outcome = (probe=%v, lic=%v), want ScopeCooldown/ScopeInsufficient", outcome, licOutcome)
		}
		if licenseHits.Load() != 1 || tokenHits.Load() != 1 {
			t.Fatalf("hits licenses=%d token=%d, want 1/1", licenseHits.Load(), tokenHits.Load())
		}
	})

	t.Run("fetchLicenses_401_post_retry_transient_error_fails_closed_as_auth_error", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		t.Cleanup(resetAntigravityAICodeProbeCaches)

		var tokenHits, licenseHits atomic.Int32
		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := tokenHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"access_token":"fresh-fetchlic-503-%d","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`, n)
		}))
		t.Cleanup(tokenSrv.Close)

		aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case sdkauth.AntigravityAICodeFetchConfigPath:
				_, _ = fmt.Fprint(w, validConfigWithLicensesJSON)
			case sdkauth.AntigravityAICodeFetchLicensesPath:
				if licenseHits.Add(1) == 1 {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = fmt.Fprint(w, `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = fmt.Fprint(w, `{"error":{"code":503,"status":"UNAVAILABLE"}}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(aicodeSrv.Close)

		origTokenEP := antigravityAICodeTokenEndpoint
		origProdEP := antigravityAICodeProdEndpoint
		antigravityAICodeTokenEndpoint = tokenSrv.URL
		antigravityAICodeProdEndpoint = aicodeSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTokenEP
			antigravityAICodeProdEndpoint = origProdEP
		})

		svc := &Service{cfg: &config.Config{}}
		auth := antigravityTestAuth("probe-fetchlic-401-503", "https://daily-cloudcode-pa.googleapis.com")
		rt := "rt-fetchlic-401-503"
		auth.Metadata["refresh_token"] = rt
		credKey := antigravityAICodeProbeCredentialKey(auth, rt)

		antigravityAICodeTokenCacheMu.Lock()
		antigravityAICodeTokenCache.Set(credKey, antigravityAICodeProbeTokenEntry{
			accessToken: "stale-fetchlic-503-0",
			expiresAt:   antigravityNowFunc().Add(time.Hour),
		})
		antigravityAICodeTokenCacheMu.Unlock()

		_, _, _, outcome, licOutcome := svc.probeAntigravityAICodeControlPlane(
			t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeV1Alpha, "direct", misc.AntigravityUserAgent(),
		)
		if outcome != antigravityAICodeProbeAuthError || licOutcome != antigravityAICodeLicenseTransientError {
			t.Fatalf("post-401 retry 503 outcome = (probe=%v, lic=%v), want AuthError/TransientError", outcome, licOutcome)
		}
		if licenseHits.Load() != 2 || tokenHits.Load() != 1 {
			t.Fatalf("hits licenses=%d token=%d, want 2/1", licenseHits.Load(), tokenHits.Load())
		}
	})
}

package cliproxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	internalregistry "github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"golang.org/x/crypto/bcrypt"
)

func TestAntigravityDynamicModelsExposedInV8ModelDefinitionsPicker(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)

	const (
		staticHydrogenID = "gemini-4-hydrogen-xhigh"
		deprecatedID     = "gemini-3.8-flash"
		businessOnlyID   = "gemini-pro-orchestrator"
		aliasTargetID    = "gemini-4-hydrogen-high"
		aliasName        = "custom-hydrogen-alias"
	)
	dynamicHydrogenIDs := []string{
		"gemini-4-hydrogen-low",
		"gemini-4-hydrogen-medium",
		"gemini-4-hydrogen-high",
		"gemini-4-hydrogen-tiered-high",
		"gemini-4-hydrogen-tiered-xhigh",
		"gemini-4-hydrogen-sonar",
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{
			"models": {
				"gemini-4-hydrogen-low": {"model": "MODEL_PLACEHOLDER_M701", "displayName": "Gemini 4 Hydrogen (Low)", "maxInputTokens": 1048576, "maxOutputTokens": 65536},
				"gemini-4-hydrogen-medium": {"model": "MODEL_PLACEHOLDER_M702", "displayName": "Gemini 4 Hydrogen (Medium)"},
				"gemini-4-hydrogen-high": {"model": "MODEL_PLACEHOLDER_M703", "displayName": "Gemini 4 Hydrogen (High)"},
				"gemini-4-hydrogen-xhigh": {"model": "MODEL_PLACEHOLDER_M704", "displayName": "Upstream Override Should Not Clobber Static"},
				"gemini-4-hydrogen-tiered-high": {"model": "MODEL_PLACEHOLDER_M705", "displayName": "Gemini 4 Hydrogen Tiered (High)"},
				"gemini-4-hydrogen-tiered-xhigh": {"model": "MODEL_PLACEHOLDER_M706", "displayName": "Gemini 4 Hydrogen Tiered (XHigh)"},
				"gemini-4-hydrogen-sonar": {"model": "MODEL_PLACEHOLDER_M707", "displayName": "Gemini 4 Hydrogen Sonar"},
				"gemini-pro-orchestrator": {"model": "MODEL_PLACEHOLDER_M667", "displayName": "Orchestrator"}
			},
			"deprecatedModelIds": {
				"gemini-3.8-flash": {"newModelId": "gemini-4-hydrogen-low", "newModelEnum": "MODEL_PLACEHOLDER_M701"}
			}
		}`)
	}))
	t.Cleanup(srv.Close)

	hash, errHash := bcrypt.GenerateFromPassword([]byte("test-secret"), bcrypt.MinCost)
	if errHash != nil {
		t.Fatalf("bcrypt.GenerateFromPassword: %v", errHash)
	}

	cfg := &config.Config{
		AuthDir: t.TempDir(),
		OAuthExcludedModels: map[string][]string{
			"antigravity": {"gemini-4-hydrogen-low"},
		},
		OAuthModelAlias: map[string][]config.OAuthModelAlias{
			"antigravity": {{Name: aliasTargetID, Alias: aliasName}},
		},
	}
	cfg.ForceModelPrefix = true
	cfg.RemoteManagement.SecretKey = string(hash)

	manager := coreauth.NewManager(nil, nil, nil)
	svc := &Service{cfg: cfg, coreManager: manager}
	cred := antigravityTestAuth("issue-8839-ag", srv.URL)
	cred.Prefix = "corp"
	cred.Metadata["refresh_token"] = "refresh-issue-8839"
	auth, errReg := manager.Register(t.Context(), cred)
	if errReg != nil {
		t.Fatalf("manager.Register: %v", errReg)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	svc.registerModelsForAuth(t.Context(), auth)
	svc.WaitAntigravityProbes()

	apiServer := api.NewServer(cfg, manager, access.NewManager(), filepath.Join(cfg.AuthDir, "config.yaml"))
	httpHandler := apiServer.Handler()

	fetchDefs := func(path string) []internalregistry.ModelInfo {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Authorization", "Bearer test-secret")
		httpHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		var payload struct {
			Channel string                       `json:"channel"`
			Models  []internalregistry.ModelInfo `json:"models"`
		}
		if errUnmarshal := json.Unmarshal(rec.Body.Bytes(), &payload); errUnmarshal != nil {
			t.Fatalf("unmarshal %s: %v", path, errUnmarshal)
		}
		return payload.Models
	}

	byID := func(models []internalregistry.ModelInfo) map[string]internalregistry.ModelInfo {
		out := make(map[string]internalregistry.ModelInfo, len(models))
		for _, m := range models {
			out[m.ID] = m
		}
		return out
	}

	// 1. v8 model-definitions must expose all discovered native IDs (including excluded and deprecated reroutes),
	// preserve static metadata for known IDs, and omit aliases, prefixes, and unauthorized business-only models.
	v8Defs := byID(fetchDefs("/v8/management/routing/model-definitions/antigravity"))
	for _, id := range append(slices.Clone(dynamicHydrogenIDs), deprecatedID) {
		if _, ok := v8Defs[id]; !ok {
			t.Fatalf("v8 model-definitions missing dynamically discovered model %q", id)
		}
	}
	if got := v8Defs[staticHydrogenID].DisplayName; got != "Gemini 4 Hydrogen" {
		t.Fatalf("static metadata clobbered for %q: display_name=%q, want %q", staticHydrogenID, got, "Gemini 4 Hydrogen")
	}
	for _, forbidden := range []string{aliasName, "corp/" + aliasName, "corp/" + dynamicHydrogenIDs[1], businessOnlyID} {
		if _, exists := v8Defs[forbidden]; exists {
			t.Fatalf("v8 model-definitions unexpectedly exposed %q", forbidden)
		}
	}

	// 2. Deprecated v0 endpoint must remain unchanged (static catalog only).
	v0Defs := byID(fetchDefs("/v0/management/model-definitions/antigravity"))
	if _, exists := v0Defs["gemini-4-hydrogen-low"]; exists {
		t.Fatal("v0 model-definitions must remain unchanged and omit dynamic models")
	}

	// 3. Routable models must still honor exclusions, aliases, and prefixes.
	if GlobalModelRegistry().ClientSupportsModel(auth.ID, "corp/gemini-4-hydrogen-low") || GlobalModelRegistry().ClientSupportsModel(auth.ID, "gemini-4-hydrogen-low") {
		t.Fatal("excluded model gemini-4-hydrogen-low must not be routable")
	}
	if !GlobalModelRegistry().ClientSupportsModel(auth.ID, "corp/"+aliasName) {
		t.Fatalf("expected aliased+prefixed route corp/%s to remain routable", aliasName)
	}

	// 4. Wildcard exclusion (*) removes all routable models but keeps dynamic candidates discoverable in v8 picker.
	svc.cfgMu.Lock()
	svc.cfg.OAuthExcludedModels["antigravity"] = []string{"*"}
	svc.cfgMu.Unlock()
	svc.registerModelsForAuth(t.Context(), auth)
	if routed := GlobalModelRegistry().GetModelsForClient(auth.ID); len(routed) != 0 {
		t.Fatalf("expected 0 routable models under wildcard exclusion, got %d", len(routed))
	}
	v8AfterWildcard := byID(fetchDefs("/v8/management/routing/model-definitions/antigravity"))
	for _, id := range dynamicHydrogenIDs {
		if _, ok := v8AfterWildcard[id]; !ok {
			t.Fatalf("v8 model-definitions lost %q under wildcard exclusion", id)
		}
	}

	// 5. Disabling the credential removes its dynamic models from the v8 picker.
	disabled := auth.Clone()
	disabled.Disabled = true
	disabled.Status = coreauth.StatusDisabled
	disabled, errUpdate := manager.Update(t.Context(), disabled)
	if errUpdate != nil {
		t.Fatalf("manager.Update(disabled): %v", errUpdate)
	}
	svc.registerModelsForAuth(t.Context(), disabled)
	v8AfterDisable := byID(fetchDefs("/v8/management/routing/model-definitions/antigravity"))
	if _, exists := v8AfterDisable["gemini-4-hydrogen-low"]; exists {
		t.Fatal("v8 model-definitions retained dynamic model after credential was disabled")
	}
	if _, ok := v8AfterDisable[staticHydrogenID]; !ok {
		t.Fatalf("v8 model-definitions missing static model %q after disable", staticHydrogenID)
	}
}

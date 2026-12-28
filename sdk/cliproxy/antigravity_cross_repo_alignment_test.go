package cliproxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/publication"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func TestCrossRepoAlignmentServiceKVCapabilitiesAndToken200RPC(t *testing.T) {
	t.Run("Home KV capability fields hydrate hints and propagate modelThinkingLevels to registered dynamic models", func(t *testing.T) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "svc-home-caps.db")); errConfigure != nil {
			t.Fatal(errConfigure)
		}
		t.Cleanup(func() {
			if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
				t.Error(errShutdown)
			}
		})

		client, active, errClient := kvstore.CurrentKVClient()
		if errClient != nil || !active {
			t.Fatalf("CurrentKVClient() active=%v err=%v", active, errClient)
		}

		homeScope := strings.Repeat("b", 64)
		auth := &coreauth.Auth{
			ID:       "home-svc-caps-1",
			Provider: "antigravity",
			Attributes: map[string]string{
				coreauth.AntigravityModelEnumHomeScopeAttribute: homeScope,
			},
			Metadata: map[string]any{"refresh_token": "rt-home-svc-caps-1"},
		}
		const targetModelID = "fixture-authorized-catalog-model"
		key := "antigravity:model-enums:v1:" + kvstore.HashKeyPart(auth.ID) + ":" + homeScope
		payload := `{
			"scope": "` + homeScope + `",
			"models": {
				"` + targetModelID + `": "MODEL_PLACEHOLDER_M701"
			},
			"midConversationDeveloperInstructionsModelIds": ["` + targetModelID + `"],
			"modelThinkingLevels": {
				"` + targetModelID + `": "THINKING_LEVEL_MAX"
			}
		}`
		if written, errSet := client.KVSet(t.Context(), key, []byte(payload), kvstore.KVSetOptions{PX: time.Minute}); errSet != nil || !written {
			t.Fatalf("KVSet() = (%v, %v), want (true, nil)", written, errSet)
		}

		svc := &Service{cfg: &config.Config{}}
		hints := antigravityModelCapabilityHints{
			ModelIDs: map[string]struct{}{
				targetModelID: {},
			},
		}
		if !svc.hydrateAntigravityCapabilityHintsFromKV(t.Context(), auth, &hints) {
			t.Fatal("hydrateAntigravityCapabilityHintsFromKV() = false, want true")
		}
		if _, ok := hints.midConversationDeveloperInstructionsModelIDs[targetModelID]; !ok {
			t.Fatalf("hydrated midConversationDeveloperInstructionsModelIDs = %v, want %s", hints.midConversationDeveloperInstructionsModelIDs, targetModelID)
		}
		if got := hints.modelThinkingLevels[targetModelID]; got != "max" {
			t.Fatalf("hydrated modelThinkingLevels[%s] = %q, want max", targetModelID, got)
		}

		for _, model := range svc.antigravityModelsForHintsWithConfig(auth, hints, &config.Config{}) {
			if model != nil && model.ID == targetModelID {
				t.Fatal("Home KV capability hints authorized a model without a verified descriptor")
			}
		}

		hints.ModelIDs[sdkauth.AntigravityOrchestratorProModelID] = struct{}{}
		hints.catalogModels = map[string]sdkauth.AntigravityCatalogModel{
			targetModelID: {DisplayName: "Verified catalog model"},
			sdkauth.AntigravityOrchestratorProModelID: {DisplayName: "Business catalog model"},
		}
		models := svc.antigravityModelsForHintsWithConfig(auth, hints, &config.Config{})
		var dynamicModel *ModelInfo
		for _, m := range models {
			if m == nil {
				continue
			}
			switch m.ID {
			case targetModelID:
				dynamicModel = m
			case sdkauth.AntigravityOrchestratorProModelID:
				t.Fatal("consumer credential published a business-only model")
			}
		}
		if dynamicModel == nil {
			t.Fatalf("expected dynamic model %s in registered models", targetModelID)
		}
		if dynamicModel.Thinking == nil || !slices.Contains(dynamicModel.Thinking.Levels, "max") {
			t.Fatalf("dynamic model Thinking = %+v, want Levels containing max", dynamicModel.Thinking)
		}

		// Verify budget-based Thinking is preserved intact while level-only Thinking appends missing levels.
		budgetModel := &ModelInfo{
			ID:       "budget-model",
			Thinking: &registry.ThinkingSupport{Min: 1024, Max: 32768},
		}
		levelOnlyModel := &ModelInfo{
			ID:       "level-only-model",
			Thinking: &registry.ThinkingSupport{Levels: []string{"low", "high"}},
		}
		published, _ := publication.BuildAntigravityCatalog([]*ModelInfo{budgetModel, levelOnlyModel}, sdkauth.AntigravityModelCapabilityHints{
			ModelThinkingLevels: map[string]string{
				"budget-model":     "max",
				"level-only-model": "max",
			},
		}, publication.AntigravityOptions{})
		if len(published) != 2 {
			t.Fatalf("got %d models", len(published))
		}
		budgetModel, levelOnlyModel = published[0], published[1]
		if len(budgetModel.Thinking.Levels) != 0 || budgetModel.Thinking.Min != 1024 || budgetModel.Thinking.Max != 32768 {
			t.Fatalf("budget-based Thinking was unexpectedly mutated: %+v", budgetModel.Thinking)
		}
		if !slices.Contains(levelOnlyModel.Thinking.Levels, "max") {
			t.Fatalf("level-only Thinking.Levels = %v, want max appended", levelOnlyModel.Thinking.Levels)
		}

		// Verify persisted hints round-trip both capability fields.
		metaVal := buildPersistedAntigravityCapabilityHintsValue("proj-1", "https://daily-cloudcode-pa.googleapis.com", hints)
		parsed, okParsed := parsePersistedAntigravityCapabilityHints(map[string]any{
			antigravityPersistedHintsMetaKey: metaVal,
		}, "proj-1", "https://daily-cloudcode-pa.googleapis.com")
		if !okParsed {
			t.Fatal("parsePersistedAntigravityCapabilityHints() ok = false, want true")
		}
		if _, ok := parsed.midConversationDeveloperInstructionsModelIDs[targetModelID]; !ok {
			t.Fatalf("persisted midConversationDeveloperInstructionsModelIDs = %v, want %s", parsed.midConversationDeveloperInstructionsModelIDs, targetModelID)
		}
		if parsed.modelThinkingLevels[targetModelID] != "max" {
			t.Fatalf("persisted modelThinkingLevels = %v, want max", parsed.modelThinkingLevels)
		}
	})

	t.Run("acquireAntigravityAICodeAccessToken gates scope cooldown strictly on 400/403 wire or mapped RPC status", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			wireStatus   int
			body         string
			wantStatus   sdkauth.AntigravityProbeStatus
			wantCooldown bool
		}{
			{
				name:         "http_200_rpc_unavailable",
				wireStatus:   http.StatusOK,
				body:         `{"error":{"code":14,"status":"UNAVAILABLE","message":"token backend down"}}`,
				wantStatus:   sdkauth.AntigravityProbeStatusTransientError,
				wantCooldown: false,
			},
			{
				name:         "http_200_empty_error_object",
				wireStatus:   http.StatusOK,
				body:         `{"error":{}}`,
				wantStatus:   sdkauth.AntigravityProbeStatusTransientError,
				wantCooldown: false,
			},
			{
				name:         "http_200_empty_error_string_without_access_token",
				wireStatus:   http.StatusOK,
				body:         `{"error":""}`,
				wantStatus:   sdkauth.AntigravityProbeStatusTransientError,
				wantCooldown: false,
			},
			{
				name:         "http_200_whitespace_error_string_without_access_token",
				wireStatus:   http.StatusOK,
				body:         `{"error":"   "}`,
				wantStatus:   sdkauth.AntigravityProbeStatusTransientError,
				wantCooldown: false,
			},
			{
				name:         "http_200_null_error_without_access_token_returns_auth_error",
				wireStatus:   http.StatusOK,
				body:         `{"error":null}`,
				wantStatus:   sdkauth.AntigravityProbeStatusAuthError,
				wantCooldown: false,
			},
			{
				name:         "http_200_rpc_500_with_scope_text_no_cooldown",
				wireStatus:   http.StatusOK,
				body:         `{"error":{"code":500,"message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				wantStatus:   sdkauth.AntigravityProbeStatusTransientError,
				wantCooldown: false,
			},
			{
				name:         "http_200_rpc_13_internal_with_scope_errorinfo_no_cooldown",
				wireStatus:   http.StatusOK,
				body:         `{"error":{"code":13,"status":"INTERNAL","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantStatus:   sdkauth.AntigravityProbeStatusTransientError,
				wantCooldown: false,
			},
			{
				name:         "http_500_wire_with_scope_text_no_cooldown",
				wireStatus:   http.StatusInternalServerError,
				body:         `{"error":{"code":500,"message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				wantStatus:   sdkauth.AntigravityProbeStatusTransientError,
				wantCooldown: false,
			},
			{
				name:         "http_500_wire_with_errorinfo_scope_no_cooldown",
				wireStatus:   http.StatusInternalServerError,
				body:         `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantStatus:   sdkauth.AntigravityProbeStatusTransientError,
				wantCooldown: false,
			},
			{
				name:         "http_500_wire_oauth_invalid_scope_no_cooldown",
				wireStatus:   http.StatusInternalServerError,
				body:         `{"error":"invalid_scope"}`,
				wantStatus:   sdkauth.AntigravityProbeStatusTransientError,
				wantCooldown: false,
			},
			{
				name:         "http_400_wire_oauth_invalid_scope_sets_cooldown",
				wireStatus:   http.StatusBadRequest,
				body:         `{"error":"invalid_scope"}`,
				wantStatus:   sdkauth.AntigravityProbeStatusScopeInsufficient,
				wantCooldown: true,
			},
			{
				name:         "http_403_wire_scope_errorinfo_sets_cooldown",
				wireStatus:   http.StatusForbidden,
				body:         `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantStatus:   sdkauth.AntigravityProbeStatusScopeInsufficient,
				wantCooldown: true,
			},
			{
				name:         "http_200_rpc_403_scope_errorinfo_sets_cooldown",
				wireStatus:   http.StatusOK,
				body:         `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantStatus:   sdkauth.AntigravityProbeStatusScopeInsufficient,
				wantCooldown: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeProbeCaches()
				t.Cleanup(resetAntigravityAICodeProbeCaches)

				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.wireStatus)
					_, _ = io.WriteString(w, tc.body)
				}))
				t.Cleanup(tokenSrv.Close)

				origURL := antigravityAICodeTokenEndpoint
				antigravityAICodeTokenEndpoint = tokenSrv.URL
				t.Cleanup(func() { antigravityAICodeTokenEndpoint = origURL })

				rt := "rt-probe-tok-" + tc.name
				auth := &coreauth.Auth{
					ID:       "probe-token-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"refresh_token": rt},
				}
				credKey := antigravityAICodeProbeCredentialKey(auth, rt)
				_, status, errTok := acquireAntigravityAICodeAccessToken(t.Context(), credKey, rt, "direct")
				if errTok == nil {
					t.Fatalf("acquireAntigravityAICodeAccessToken(%s) error = nil, want error", tc.name)
				}
				if status != tc.wantStatus {
					t.Fatalf("status = %v, want %v", status, tc.wantStatus)
				}
				if gotCooldown := helps.IsAntigravityAICodeScopeCooldown(credKey, antigravityNowFunc()); gotCooldown != tc.wantCooldown {
					t.Fatalf("IsAntigravityAICodeScopeCooldown = %v, want %v", gotCooldown, tc.wantCooldown)
				}
			})
		}
	})

	t.Run("probeAntigravityAICodeControlPlane classifies HTTP 429 strict denials as strict denial not transient rate limit", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			wireStatus  int
			body        string
			wantOutcome antigravityAICodeProbeOutcome
		}{
			{
				name:        "http_429_account_suspended",
				wireStatus:  http.StatusTooManyRequests,
				body:        `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_SUSPENDED"}]}}`,
				wantOutcome: antigravityAICodeProbeStrictDenial,
			},
			{
				name:        "http_429_prepaid_balance_exceeded",
				wireStatus:  http.StatusTooManyRequests,
				body:        `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"PREPAID_BALANCE_EXCEEDED"}]}}`,
				wantOutcome: antigravityAICodeProbeStrictDenial,
			},
			{
				name:        "http_200_inband_resource_exhausted_hard_billing",
				wireStatus:  http.StatusOK,
				body:        `{"error":{"code":8,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"GEMINI_ENTERPRISE_USER_QUOTA_EXCEEDED"}]}}`,
				wantOutcome: antigravityAICodeProbeStrictDenial,
			},
			{
				name:        "http_429_plain_rate_limit_is_not_a_policy_denial",
				wireStatus:  http.StatusTooManyRequests,
				body:        `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota temporarily exhausted"}}`,
				wantOutcome: antigravityAICodeProbeRateLimited,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeProbeCaches()
				t.Cleanup(resetAntigravityAICodeProbeCaches)

				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"access_token":"aicode-probe-429-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
				}))
				t.Cleanup(tokenSrv.Close)

				aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.wireStatus)
					_, _ = io.WriteString(w, tc.body)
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
				rt := "rt-probe-429-" + tc.name
				auth := &coreauth.Auth{
					ID:       "probe-429-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"refresh_token": rt},
				}
				_, _, _, outcome, _ := svc.probeAntigravityAICodeControlPlane(t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeAuto, "direct", "antigravity/2.36.0")
				if outcome != tc.wantOutcome {
					t.Fatalf("probeAntigravityAICodeControlPlane(%s) outcome = %v, want %v", tc.name, outcome, tc.wantOutcome)
				}
			})
		}
	})

	t.Run("probeAntigravityAICodeControlPlane ignores typeless scope metadata when caching a bare denial and honors non-2xx wire status over inner RPC code", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			wireStatus   int
			body         string
			wantOutcome  antigravityAICodeProbeOutcome
			wantCooldown bool
		}{
			{
				name:         "http_403_permission_denied_with_typeless_scope_detail_is_cached_without_scope_cooldown",
				wireStatus:   http.StatusForbidden,
				body:         `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantOutcome:  antigravityAICodeProbeBackendPermissionDenied,
				wantCooldown: false,
			},
			{
				name:         "http_403_wire_with_inner_401_access_token_expired_is_strict_denial",
				wireStatus:   http.StatusForbidden,
				body:         `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
				wantOutcome:  antigravityAICodeProbeStrictDenial,
				wantCooldown: false,
			},
			{
				name:         "http_500_wire_with_inner_403_scope_errorinfo_is_transient_without_cooldown",
				wireStatus:   http.StatusInternalServerError,
				body:         `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				wantOutcome:  antigravityAICodeProbeTransientError,
				wantCooldown: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeProbeCaches()
				t.Cleanup(resetAntigravityAICodeProbeCaches)

				tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"access_token":"aicode-probe-wire-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
				}))
				t.Cleanup(tokenSrv.Close)

				var configCalls atomic.Int32
				aicodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					configCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.wireStatus)
					_, _ = io.WriteString(w, tc.body)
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
				rt := "rt-probe-wire-" + tc.name
				auth := &coreauth.Auth{
					ID:       "probe-wire-" + tc.name,
					Provider: "antigravity",
					Metadata: map[string]any{"refresh_token": rt},
				}
				credKey := antigravityAICodeProbeCredentialKey(auth, rt)
				_, _, _, outcome, _ := svc.probeAntigravityAICodeControlPlane(t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeAuto, "direct", "antigravity/2.36.0")
				if outcome != tc.wantOutcome {
					t.Fatalf("probeAntigravityAICodeControlPlane(%s) outcome = %v, want %v", tc.name, outcome, tc.wantOutcome)
				}
				if gotCooldown := helps.IsAntigravityAICodeScopeCooldown(credKey, antigravityNowFunc()); gotCooldown != tc.wantCooldown {
					t.Fatalf("probeAntigravityAICodeControlPlane(%s) IsAntigravityAICodeScopeCooldown = %v, want %v", tc.name, gotCooldown, tc.wantCooldown)
				}
				if tc.wantOutcome == antigravityAICodeProbeBackendPermissionDenied {
					_, _, _, outcome, _ = svc.probeAntigravityAICodeControlPlane(t.Context(), auth, svc.cfg, internalconfig.AntigravityAICodeEndpointModeAuto, "direct", "antigravity/2.36.0")
					if outcome != antigravityAICodeProbeBackendPermissionDenied || configCalls.Load() != 1 {
						t.Fatalf("cached control-plane refusal = %v, fetchConfig calls = %d", outcome, configCalls.Load())
					}
				}

			})
		}
	})
}

func TestAntigravityProbeScopeCooldownThenInferenceWarnsOnce(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	resetAntigravityAICodeProbeCaches()
	t.Cleanup(resetAntigravityAICodeProbeCaches)

	origLevel := log.GetLevel()
	log.SetLevel(log.WarnLevel)
	t.Cleanup(func() { log.SetLevel(origLevel) })
	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)

	var tokenHits atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_scope","error_description":"scope not granted"}`)
	}))
	t.Cleanup(tokenSrv.Close)

	var ccpaHits atomic.Int32
	ccpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ccpaHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok-v1internal"}]},"finishReason":"STOP"}]}}`)
	}))
	t.Cleanup(ccpaSrv.Close)

	origTokenEP := antigravityAICodeTokenEndpoint
	antigravityAICodeTokenEndpoint = tokenSrv.URL
	t.Cleanup(func() { antigravityAICodeTokenEndpoint = origTokenEP })

	cfg := &config.Config{
		Antigravity: internalconfig.AntigravityConfig{
			AICodeEndpointMode: internalconfig.AntigravityAICodeEndpointModeAuto,
		},
	}

	countSignOutWarns := func(authID string) int {
		n := 0
		for _, entry := range hook.AllEntries() {
			if entry.Level == log.WarnLevel &&
				entry.Data["flag"] == coreauth.AntigravityAICodeFlagSignOutMissingAICodeScope &&
				entry.Data["auth_id"] == authID {
				n++
			}
		}
		return n
	}

	t.Run("probe triggers scope cooldown first then subsequent inference hits cooldown and warns exactly once", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		hook.Reset()
		tokenHits.Store(0)
		ccpaHits.Store(0)

		auth := &coreauth.Auth{
			ID:                "probe-first-warn-once",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Attributes: map[string]string{
				"base_url": ccpaSrv.URL,
			},
			Metadata: map[string]any{
				"access_token":  "broad-tok-probe-first",
				"refresh_token": "rt-probe-first-warn-once",
				"expired":       time.Now().Add(2 * time.Hour).Format(time.RFC3339),
				"project_id":    "proj-probe-first",
				"paid_tier":     "g1-pro-tier",
			},
		}
		if ok := coreauth.StoreAntigravityModelCatalogFull(
			context.Background(),
			auth,
			map[string]string{"gemini-3-flash": "MODEL_GEMINI_3_FLASH"},
			nil, nil, nil, nil,
			&coreauth.AntigravityAICodeCatalogMetadata{
				UserTier: "g1-pro-tier",
				ExperimentFlags: map[string]bool{
					coreauth.AntigravityAICodeFlagEnableInferenceTrafficMigration: true,
					coreauth.AntigravityAICodeFlagSignOutMissingAICodeScope:       true,
				},
				FlagsLoaded:      true,
				RouteFingerprint: coreauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
			},
		); !ok {
			t.Fatal("StoreAntigravityModelCatalogFull() = false, want true")
		}
		t.Cleanup(func() {
			_, _ = coreauth.ClearStaleRouteAntigravityModelEnumSnapshotWithStatus(context.Background(), auth, "", true)
		})

		svc := &Service{cfg: cfg}
		_, _, _, outcome, _ := svc.probeAntigravityAICodeControlPlane(
			t.Context(),
			auth,
			cfg,
			internalconfig.AntigravityAICodeEndpointModeAuto,
			"direct",
			"antigravity/2.36.0",
		)
		if outcome != antigravityAICodeProbeScopeCooldown {
			t.Fatalf("probeAntigravityAICodeControlPlane() outcome = %v, want scope cooldown", outcome)
		}
		if got := countSignOutWarns(auth.ID); got != 1 {
			t.Fatalf("warning count after SDK probe = %d, want 1", got)
		}

		// Subsequent inference request hits the already-active scope cooldown and fails closed
		// with 403 instead of falling back to v1internal, without emitting a duplicate warning.
		exec := runtimeexecutor.NewAntigravityExecutor(cfg)
		_, errExec := exec.Execute(t.Context(), auth, cliproxyexecutor.Request{
			Model:   "gemini-3-flash",
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
		})
		if errExec == nil || !strings.Contains(errExec.Error(), "upstream AICode scope denied") {
			t.Fatalf("Execute() error = %v, want AICode scope denied error", errExec)
		}
		if ccpaHits.Load() != 0 {
			t.Fatalf("ccpaHits = %d, want 0 (must not fall back to v1internal)", ccpaHits.Load())
		}
		if got := tokenHits.Load(); got != 1 {
			t.Fatalf("tokenHits after probe + inference = %d, want 1 (inference must hit cooldown)", got)
		}
		if got := countSignOutWarns(auth.ID); got != 1 {
			t.Fatalf("warning count after probe + inference = %d, want exactly 1", got)
		}
	})

	t.Run("probe triggers cooldown before flag is enabled then subsequent inference warns once", func(t *testing.T) {
		resetAntigravityAICodeProbeCaches()
		hook.Reset()
		tokenHits.Store(0)
		ccpaHits.Store(0)

		auth := &coreauth.Auth{
			ID:                "probe-no-flag-then-inference",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Attributes: map[string]string{
				"base_url": ccpaSrv.URL,
			},
			Metadata: map[string]any{
				"access_token":  "broad-tok-probe-noflag",
				"refresh_token": "rt-probe-no-flag-then-inference",
				"expired":       time.Now().Add(2 * time.Hour).Format(time.RFC3339),
				"project_id":    "proj-probe-noflag",
				"paid_tier":     "g1-pro-tier",
			},
		}

		// Probe triggers scope cooldown before snapshot enables sign-out-missing-aicode-scope.
		svc := &Service{cfg: cfg}
		_, _, _, outcome, _ := svc.probeAntigravityAICodeControlPlane(
			t.Context(),
			auth,
			cfg,
			internalconfig.AntigravityAICodeEndpointModeAuto,
			"direct",
			"antigravity/2.36.0",
		)
		if outcome != antigravityAICodeProbeScopeCooldown {
			t.Fatalf("probeAntigravityAICodeControlPlane() outcome = %v, want scope cooldown", outcome)
		}
		if got := countSignOutWarns(auth.ID); got != 0 {
			t.Fatalf("warning count before flag loaded = %d, want 0", got)
		}

		// Snapshot now has sign-out-missing-aicode-scope=true; two inference calls hit cooldown -> warn once.
		if ok := coreauth.StoreAntigravityModelCatalogFull(
			context.Background(),
			auth,
			map[string]string{"gemini-3-flash": "MODEL_GEMINI_3_FLASH"},
			nil, nil, nil, nil,
			&coreauth.AntigravityAICodeCatalogMetadata{
				UserTier: "g1-pro-tier",
				ExperimentFlags: map[string]bool{
					coreauth.AntigravityAICodeFlagEnableInferenceTrafficMigration: true,
					coreauth.AntigravityAICodeFlagSignOutMissingAICodeScope:       true,
				},
				FlagsLoaded:      true,
				RouteFingerprint: coreauth.AntigravitySnapshotRouteFingerprint(auth, cfg),
			},
		); !ok {
			t.Fatal("StoreAntigravityModelCatalogFull() = false, want true")
		}
		t.Cleanup(func() {
			_, _ = coreauth.ClearStaleRouteAntigravityModelEnumSnapshotWithStatus(context.Background(), auth, "", true)
		})

		exec := runtimeexecutor.NewAntigravityExecutor(cfg)
		for i := 0; i < 2; i++ {
			if _, errExec := exec.Execute(t.Context(), auth, cliproxyexecutor.Request{
				Model:   "gemini-3-flash",
				Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatGemini,
				ResponseFormat: sdktranslator.FormatGemini,
			}); errExec == nil || !strings.Contains(errExec.Error(), "upstream AICode scope denied") {
				t.Fatalf("Execute() #%d error = %v, want AICode scope denied error", i+1, errExec)
			}
		}
		if ccpaHits.Load() != 0 {
			t.Fatalf("ccpaHits = %d, want 0 (must not fall back to v1internal)", ccpaHits.Load())
		}
		if got := tokenHits.Load(); got != 1 {
			t.Fatalf("tokenHits after probe + two inferences = %d, want 1", got)
		}
		if got := countSignOutWarns(auth.ID); got != 1 {
			t.Fatalf("warning count after two inference calls on active cooldown = %d, want exactly 1", got)
		}
	})

	t.Run("cold-start prod fetchConfig enables preprod and sign-out flag then preprod scope failure emits operator warning", func(t *testing.T) {
		t.Setenv("AICODE_ENDPOINT_URL", "")
		resetAntigravityAICodeProbeCaches()
		hook.Reset()

		var prodHits atomic.Int32
		var preprodHits atomic.Int32

		okTokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"aicode-coldstart-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)
		}))
		t.Cleanup(okTokenSrv.Close)

		prodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			prodHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{
				"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-prod"]}},
				"experimentConfig": {
					"experimentFlags": [
						{"name": "use-aicode-preprod-endpoint", "boolValue": true},
						{"name": "sign-out-missing-aicode-scope", "boolValue": true}
					]
				},
				"availableExperiences": [
					{"name": "exp-prod", "model": {"modelId": "gemini-3-flash"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M18"}}
				]
			}`)
		}))
		t.Cleanup(prodSrv.Close)

		preprodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			preprodHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Request had insufficient authentication scopes.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`)
		}))
		t.Cleanup(preprodSrv.Close)

		origTok := antigravityAICodeTokenEndpoint
		origProd := antigravityAICodeProdEndpoint
		origPreprod := antigravityAICodePreprodEndpoint
		antigravityAICodeTokenEndpoint = okTokenSrv.URL
		antigravityAICodeProdEndpoint = prodSrv.URL
		antigravityAICodePreprodEndpoint = preprodSrv.URL
		t.Cleanup(func() {
			antigravityAICodeTokenEndpoint = origTok
			antigravityAICodeProdEndpoint = origProd
			antigravityAICodePreprodEndpoint = origPreprod
		})

		// Cold-start credential with NO prior snapshot in KV/registry.
		auth := &coreauth.Auth{
			ID:                "cold-start-prod-preprod-scope-warn",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok-coldstart",
				"refresh_token": "rt-cold-start-prod-preprod-scope-warn",
				"expired":       time.Now().Add(2 * time.Hour).Format(time.RFC3339),
				"project_id":    "proj-coldstart",
			},
		}

		svc := &Service{cfg: cfg}
		_, _, _, outcome, _ := svc.probeAntigravityAICodeControlPlane(
			t.Context(),
			auth,
			cfg,
			internalconfig.AntigravityAICodeEndpointModeAuto,
			"direct",
			"antigravity/2.36.0",
		)
		if outcome != antigravityAICodeProbeScopeCooldown {
			t.Fatalf("probeAntigravityAICodeControlPlane() outcome = %v, want scope cooldown", outcome)
		}
		if prodHits.Load() != 1 || preprodHits.Load() != 1 {
			t.Fatalf("hits prod=%d preprod=%d, want 1/1", prodHits.Load(), preprodHits.Load())
		}
		if got := countSignOutWarns(auth.ID); got != 1 {
			t.Fatalf("cold-start prod->preprod scope failure warning count = %d, want 1", got)
		}
	})
}

func TestAntigravityCapabilityHintsRoundTripAllCatalogFields(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
		t.Fatal(errShutdown)
	}
	if errConfigure := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "svc-full-caps.db")); errConfigure != nil {
		t.Fatal(errConfigure)
	}
	t.Cleanup(func() {
		if errShutdown := kvstore.ShutdownLocal(); errShutdown != nil {
			t.Error(errShutdown)
		}
	})

	sdkHints := sdkauth.AntigravityModelCapabilityHints{
		ModelIDs:                    map[string]struct{}{"gemini-3.1-pro-high": {}},
		AdaptiveThinkingModelIDs:    map[string]struct{}{"gemini-3.1-pro-high": {}},
		ThoughtCirculationModelIDs:  map[string]struct{}{"gemini-3.1-pro-high": {}},
		DeferredToolLoadingModelIDs: map[string]struct{}{"gemini-3.1-pro-high": {}},
		ModelThinkingLevels:         map[string]string{"gemini-3.1-pro-high": "max"},
		TieredModelIDs: &sdkauth.AntigravityTieredModelConfig{
			FlashLite: []string{"gemini-3.1-flash-lite"},
			Flash:     []string{"gemini-3-flash"},
			Pro:       []string{"gemini-3.1-pro-high"},
		},
	}

	converted := convertSDKCapabilityHints(sdkHints)
	cloned := converted.clone()
	if _, ok := cloned.adaptiveThinkingModelIDs["gemini-3.1-pro-high"]; !ok {
		t.Fatalf("clone lost adaptiveThinkingModelIDs: %v", cloned.adaptiveThinkingModelIDs)
	}
	if _, ok := cloned.thoughtCirculationModelIDs["gemini-3.1-pro-high"]; !ok {
		t.Fatalf("clone lost thoughtCirculationModelIDs: %v", cloned.thoughtCirculationModelIDs)
	}
	if _, ok := cloned.deferredToolLoadingModelIDs["gemini-3.1-pro-high"]; !ok {
		t.Fatalf("clone lost deferredToolLoadingModelIDs: %v", cloned.deferredToolLoadingModelIDs)
	}
	if cloned.tieredModelIDs == nil || !slices.Equal(cloned.tieredModelIDs.Pro, []string{"gemini-3.1-pro-high"}) {
		t.Fatalf("clone lost tieredModelIDs: %#v", cloned.tieredModelIDs)
	}

	// Verify persisted metadata round-trip preserves all 4 fields.
	metaVal := buildPersistedAntigravityCapabilityHintsValue("proj-caps", "https://daily-cloudcode-pa.googleapis.com", converted)
	parsed, okParsed := parsePersistedAntigravityCapabilityHints(map[string]any{
		antigravityPersistedHintsMetaKey: metaVal,
	}, "proj-caps", "https://daily-cloudcode-pa.googleapis.com")
	if !okParsed {
		t.Fatal("parsePersistedAntigravityCapabilityHints() ok = false, want true")
	}
	if _, ok := parsed.adaptiveThinkingModelIDs["gemini-3.1-pro-high"]; !ok {
		t.Fatalf("persisted adaptiveThinkingModelIDs = %v", parsed.adaptiveThinkingModelIDs)
	}
	if _, ok := parsed.thoughtCirculationModelIDs["gemini-3.1-pro-high"]; !ok {
		t.Fatalf("persisted thoughtCirculationModelIDs = %v", parsed.thoughtCirculationModelIDs)
	}
	if _, ok := parsed.deferredToolLoadingModelIDs["gemini-3.1-pro-high"]; !ok {
		t.Fatalf("persisted deferredToolLoadingModelIDs = %v", parsed.deferredToolLoadingModelIDs)
	}
	if parsed.tieredModelIDs == nil ||
		!slices.Equal(parsed.tieredModelIDs.FlashLite, []string{"gemini-3.1-flash-lite"}) ||
		!slices.Equal(parsed.tieredModelIDs.Flash, []string{"gemini-3-flash"}) ||
		!slices.Equal(parsed.tieredModelIDs.Pro, []string{"gemini-3.1-pro-high"}) {
		t.Fatalf("persisted tieredModelIDs = %#v", parsed.tieredModelIDs)
	}

	// Verify core KV store -> hydrateAntigravityCapabilityHintsFromKV round-trip.
	manager := coreauth.NewManager(nil, nil, nil)
	auth, errReg := manager.Register(t.Context(), &coreauth.Auth{
		ID:       "svc-full-caps-auth",
		Provider: "antigravity",
		Metadata: map[string]any{"refresh_token": "rt-svc-full-caps"},
	})
	if errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}
	coreCaps := buildCoreModelCatalogCapabilities(converted)
	if coreCaps == nil {
		t.Fatal("buildCoreModelCatalogCapabilities() = nil, want non-nil")
	}
	if !manager.StoreAntigravityModelCatalogWithCapabilities(
		t.Context(),
		auth,
		map[string]string{"gemini-3.1-pro-high": "MODEL_PLACEHOLDER_M37"},
		nil, nil, nil, nil, nil,
		coreCaps,
	) {
		t.Fatal("StoreAntigravityModelCatalogWithCapabilities() = false, want true")
	}

	svc := &Service{cfg: &config.Config{}, coreManager: manager}
	hydrated := antigravityModelCapabilityHints{ModelIDs: map[string]struct{}{"gemini-3.1-pro-high": {}}}
	if !svc.hydrateAntigravityCapabilityHintsFromKV(t.Context(), auth, &hydrated) {
		t.Fatal("hydrateAntigravityCapabilityHintsFromKV() = false, want true")
	}
	if _, ok := hydrated.adaptiveThinkingModelIDs["gemini-3.1-pro-high"]; !ok {
		t.Fatalf("hydrated adaptiveThinkingModelIDs = %v", hydrated.adaptiveThinkingModelIDs)
	}
	if _, ok := hydrated.thoughtCirculationModelIDs["gemini-3.1-pro-high"]; !ok {
		t.Fatalf("hydrated thoughtCirculationModelIDs = %v", hydrated.thoughtCirculationModelIDs)
	}
	if _, ok := hydrated.deferredToolLoadingModelIDs["gemini-3.1-pro-high"]; !ok {
		t.Fatalf("hydrated deferredToolLoadingModelIDs = %v", hydrated.deferredToolLoadingModelIDs)
	}
	if hydrated.tieredModelIDs == nil ||
		!slices.Equal(hydrated.tieredModelIDs.FlashLite, []string{"gemini-3.1-flash-lite"}) ||
		!slices.Equal(hydrated.tieredModelIDs.Flash, []string{"gemini-3-flash"}) ||
		!slices.Equal(hydrated.tieredModelIDs.Pro, []string{"gemini-3.1-pro-high"}) {
		t.Fatalf("hydrated tieredModelIDs = %#v", hydrated.tieredModelIDs)
	}
}

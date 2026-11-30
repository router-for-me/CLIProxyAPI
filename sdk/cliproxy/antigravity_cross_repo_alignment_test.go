package cliproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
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
		targetModelID := sdkauth.AntigravityOrchestratorProModelID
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

		models := svc.antigravityModelsForHintsWithConfig(auth, hints, &config.Config{})
		var dynamicModel *ModelInfo
		for _, m := range models {
			if m != nil && m.ID == targetModelID {
				dynamicModel = m
				break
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
		applyAntigravityFetchedModelCapabilities([]*ModelInfo{budgetModel, levelOnlyModel}, antigravityModelCapabilityHints{
			modelThinkingLevels: map[string]string{
				"budget-model":     "max",
				"level-only-model": "max",
			},
		})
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
				name:         "http_200_null_error_without_scope_sets_cooldown",
				wireStatus:   http.StatusOK,
				body:         `{"error":null}`,
				wantStatus:   sdkauth.AntigravityProbeStatusScopeInsufficient,
				wantCooldown: true,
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
				name:        "http_429_plain_rate_limit_remains_transient",
				wireStatus:  http.StatusTooManyRequests,
				body:        `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota temporarily exhausted"}}`,
				wantOutcome: antigravityAICodeProbeTransientError,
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

	t.Run("probeAntigravityAICodeControlPlane ignores typeless scope detail for 19.3 fallback and honors non-2xx wire status over inner RPC code", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			wireStatus   int
			body         string
			wantOutcome  antigravityAICodeProbeOutcome
			wantCooldown bool
		}{
			{
				name:         "http_403_permission_denied_with_typeless_scope_detail_falls_back_without_cooldown",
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
			})
		}
	})
}

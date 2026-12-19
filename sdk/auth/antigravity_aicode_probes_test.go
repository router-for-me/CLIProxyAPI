package auth

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
)

type aicodeProbeRoundTripper func(*http.Request) (*http.Response, error)

func (f aicodeProbeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAICodeControlPlaneFetchHelpers(t *testing.T) {
	t.Run("FetchAICodeLicenses GET /v1alpha:fetchLicenses", func(t *testing.T) {
		var seenMethod, seenURL, seenAuth, seenProject, seenContentType string
		client := &http.Client{
			Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
				seenMethod = req.Method
				seenURL = req.URL.String()
				seenAuth = req.Header.Get("Authorization")
				seenProject = req.Header.Get("X-Goog-User-Project")
				seenContentType = req.Header.Get("Content-Type")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{
						"licenses": [
							{
								"userTier": "g1-pro-tier",
								"tierDisplayName": "Google AI Pro",
								"upgradeSubscription": {"text": "Upgrade", "url": "https://one.google.com", "buttonText": "Go Ultra"}
							}
						]
					}`)),
				}, nil
			}),
		}
		resp, status, errFetch := FetchAICodeLicenses(context.Background(), AICodeProbeRequest{
			AccessToken:  "aicode-bearer-1",
			QuotaProject: "quota-proj-1",
			HTTPClient:   client,
		})
		if errFetch != nil || status != AntigravityProbeStatusSuccess {
			t.Fatalf("FetchAICodeLicenses = (status=%v, err=%v), want Success", status, errFetch)
		}
		if seenMethod != http.MethodGet || seenURL != "https://aicode.googleapis.com/v1alpha:fetchLicenses" {
			t.Fatalf("request = %s %s", seenMethod, seenURL)
		}
		if seenAuth != "Bearer aicode-bearer-1" || seenProject != "quota-proj-1" || seenContentType != "" {
			t.Fatalf("headers: auth=%q proj=%q ct=%q", seenAuth, seenProject, seenContentType)
		}
		if resp.UserTier != "g1-pro-tier" || len(resp.Licenses) != 1 || resp.Licenses[0].TierDisplayName != "Google AI Pro" {
			t.Fatalf("unexpected licenses response: %+v", resp)
		}
		if resp.Licenses[0].UpgradeSubscription == nil || resp.Licenses[0].UpgradeSubscription.URL != "https://one.google.com" {
			t.Fatalf("missing upgradeSubscription: %+v", resp.Licenses[0])
		}
	})

	t.Run("FetchAICodeQuotaStatus GET /v1alpha:fetchQuotaStatus", func(t *testing.T) {
		client := &http.Client{
			Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.String() != "https://aicode.googleapis.com/v1alpha:fetchQuotaStatus" {
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{
						"buckets": [
							{"remainingFraction": 0.75, "resetTime": "2026-11-28T00:00:00Z", "quotaType": "REQUESTS", "model": {"modelId": "gemini-4-carbon-high", "displayName": "Gemini 4"}}
						],
						"quotaSummary": {
							"description": "Weekly quota",
							"groups": [
								{
									"displayName": "Pro",
									"buckets": [
										{"bucketId": "b1", "displayName": "Pro Bucket", "remainingFraction": 0.5, "resetTime": "2026-11-28T01:00:00Z"}
									]
								}
							],
							"bankedResets": [
								{"resetId": "rst-1", "claimable": true, "remainingCount": 2, "bucketIds": ["b1"]}
							]
						},
						"availableCredits": [
							{"creditType": "GOOGLE_ONE_AI", "creditAmount": 250, "minimumUsableCreditAmount": 10}
						]
					}`)),
				}, nil
			}),
		}
		resp, status, errFetch := FetchAICodeQuotaStatus(context.Background(), AICodeProbeRequest{
			AccessToken: "aicode-bearer-2",
			HTTPClient:  client,
		})
		if errFetch != nil || status != AntigravityProbeStatusSuccess {
			t.Fatalf("FetchAICodeQuotaStatus = (status=%v, err=%v)", status, errFetch)
		}
		if len(resp.Buckets) != 1 || resp.Buckets[0].ModelID != "gemini-4-carbon-high" || resp.Buckets[0].RemainingFraction != 0.75 {
			t.Fatalf("unexpected buckets: %+v", resp.Buckets)
		}
		if resp.QuotaSummary == nil || len(resp.QuotaSummary.Groups) != 1 || len(resp.QuotaSummary.Groups[0].Buckets) != 1 || resp.QuotaSummary.Groups[0].Buckets[0].BucketID != "b1" {
			t.Fatalf("unexpected quotaSummary: %+v", resp.QuotaSummary)
		}
		if len(resp.QuotaSummary.BankedResets) != 1 || resp.QuotaSummary.BankedResets[0].ResetID != "rst-1" || !resp.QuotaSummary.BankedResets[0].Claimable {
			t.Fatalf("unexpected bankedResets: %+v", resp.QuotaSummary.BankedResets)
		}
		if len(resp.AvailableCredits) != 1 || resp.AvailableCredits[0].CreditType != "GOOGLE_ONE_AI" || resp.AvailableCredits[0].CreditAmount != 250 {
			t.Fatalf("unexpected availableCredits: %+v", resp.AvailableCredits)
		}
	})

	t.Run("FetchAICodeConfig GET /v1alpha:fetchConfig parses experiences models and flags", func(t *testing.T) {
		client := &http.Client{
			Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.String() != "https://aicode.googleapis.com/v1alpha:fetchConfig" {
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{
						"experimentConfig": {
							"enabledExperimentIds": [101, 202],
							"experimentFlags": [
								{"name": "use-aicode-jetski-endpoint", "boolValue": true},
								{"name": "default-tier", "stringValue": "pro"}
							]
						},
						"availableExperiences": [
							{
								"name": "chat-gemini-4-carbon-high",
								"model": {"modelId": "gemini-4-carbon-high", "baseModelId": "gemini-4-pro", "displayName": "Gemini 4 Carbon", "modelProvider": "GOOGLE"},
								"surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M37", "disabled": false}
							},
							{
								"name": "disabled-exp",
								"model": {"modelId": "gemini-disabled"},
								"surfaceConfig": {"disabled": true}
							}
						],
						"availableModels": [
							{"modelId": "gemini-4-carbon-high", "displayName": "Gemini 4 Carbon", "outputTokenLimit": 65536, "supportedThinkingLevels": ["LOW", "HIGH"]}
						]
					}`)),
				}, nil
			}),
		}
		resp, status, errFetch := FetchAICodeConfig(context.Background(), AICodeProbeRequest{
			AccessToken: "aicode-bearer-3",
			HTTPClient:  client,
		})
		if errFetch != nil || status != AntigravityProbeStatusSuccess {
			t.Fatalf("FetchAICodeConfig = (status=%v, err=%v)", status, errFetch)
		}
		if len(resp.EnabledExperimentIDs) != 2 || len(resp.ExperimentFlags) != 2 {
			t.Fatalf("unexpected experiments: ids=%v flags=%+v", resp.EnabledExperimentIDs, resp.ExperimentFlags)
		}
		if resp.ExperimentFlags[0].Name != "use-aicode-jetski-endpoint" || resp.ExperimentFlags[0].BoolValue == nil || !*resp.ExperimentFlags[0].BoolValue {
			t.Fatalf("unexpected flag[0]: %+v", resp.ExperimentFlags[0])
		}
		if len(resp.AvailableExperiences) != 2 || len(resp.AvailableModels) != 1 {
			t.Fatalf("experiences=%d models=%d, want 2/1", len(resp.AvailableExperiences), len(resp.AvailableModels))
		}
		if got := resp.ModelToExperience["gemini-4-carbon-high"]; got != "chat-gemini-4-carbon-high" {
			t.Fatalf("ModelToExperience[gemini-4-carbon-high] = %q, want chat-gemini-4-carbon-high", got)
		}
		if _, hasDisabled := resp.ModelToExperience["gemini-disabled"]; hasDisabled {
			t.Fatal("disabled experience must not populate ModelToExperience")
		}
	})

	t.Run("403 ACCESS_TOKEN_SCOPE_INSUFFICIENT preserves body and returns ScopeInsufficient", func(t *testing.T) {
		const errBody = `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`
		client := &http.Client{
			Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(errBody)),
				}, nil
			}),
		}
		_, status, errFetch := FetchAICodeLicenses(context.Background(), AICodeProbeRequest{
			AccessToken: "stale-tok",
			HTTPClient:  client,
		})
		if status != AntigravityProbeStatusScopeInsufficient {
			t.Fatalf("status = %v, want ScopeInsufficient", status)
		}
		var httpErr *antigravity.HTTPStatusError
		if !errors.As(errFetch, &httpErr) || httpErr == nil || string(httpErr.ResponseBody()) != errBody {
			t.Fatalf("err = %v, want *antigravity.HTTPStatusError with full body", errFetch)
		}
	})

	t.Run("plain 403 PERMISSION_DENIED returns BackendPermissionDenied", func(t *testing.T) {
		const errBody = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied"}}`
		client := &http.Client{
			Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(errBody)),
				}, nil
			}),
		}
		_, status, errFetch := FetchAICodeLicenses(context.Background(), AICodeProbeRequest{
			AccessToken: "denied-tok",
			HTTPClient:  client,
		})
		if status != AntigravityProbeStatusBackendPermissionDenied || errFetch == nil {
			t.Fatalf("status=%v err=%v, want BackendPermissionDenied", status, errFetch)
		}
	})

	t.Run("default probe transport uses HTTP/1.1 with ALPN omitted", func(t *testing.T) {
		tr, errTr := newAntigravityProbeTransport("")
		if errTr != nil {
			t.Fatalf("newAntigravityProbeTransport error: %v", errTr)
		}
		if tr == nil {
			t.Fatal("expected non-nil *http.Transport")
		}
		if tr.ForceAttemptHTTP2 || tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 {
			t.Fatalf("probe transport must enforce HTTP/1.1: ForceAttemptHTTP2=%v TLSNextProto=%#v", tr.ForceAttemptHTTP2, tr.TLSNextProto)
		}
		if tr.TLSClientConfig == nil || len(tr.TLSClientConfig.NextProtos) != 0 {
			t.Fatalf("probe transport must omit ALPN NextProtos: %#v", tr.TLSClientConfig)
		}
	})
}

func TestAICodeSurfaceConfigParsingCloneAndDefaultExperience(t *testing.T) {
	const payload = `{
		"agySurfaceConfig": {
			"imageGenerationExperiences": {"experienceNames": ["img-1", "img-2"], "defaultExperience": "img-default"},
			"commitMessageExperiences": {"experienceNames": ["commit-1"], "defaultExperience": "commit-default"},
			"webSearchExperiences": {"experienceNames": ["search-1"], "defaultExperience": "search-default"},
			"agentExperiences": {"experienceNames": ["agent-1", "agent-2"], "defaultExperience": "agent-default"},
			"tieredFlashLiteExperiences": {"experienceNames": ["fl-1"], "defaultExperience": "fl-default"},
			"tieredFlashExperiences": {"experienceNames": ["f-1"], "defaultExperience": "f-default"},
			"tieredProExperiences": {"experienceNames": ["p-1"], "defaultExperience": "p-default"},
			"audioTranscriptionExperiences": {"experienceNames": ["audio-1"], "defaultExperience": "audio-default"}
		}
	}`

	cfg, ok := ParseAICodeConfig([]byte(payload))
	if !ok || cfg == nil || cfg.SurfaceConfig == nil {
		t.Fatalf("ParseAICodeConfig failed to parse agySurfaceConfig: ok=%v cfg=%+v", ok, cfg)
	}
	sc := cfg.SurfaceConfig
	if sc.IsEmpty() {
		t.Fatal("SurfaceConfig.IsEmpty() = true, want false")
	}
	if got := sc.DefaultExperienceForRequestType("image_gen"); got != "img-default" {
		t.Fatalf("image_gen = %q, want img-default", got)
	}
	if got := sc.DefaultExperienceForRequestType("generate_commit_message"); got != "commit-default" {
		t.Fatalf("generate_commit_message = %q, want commit-default", got)
	}
	if got := sc.DefaultExperienceForRequestType("web_search"); got != "search-default" {
		t.Fatalf("web_search = %q, want search-default", got)
	}
	for _, rt := range []string{"agent", "custom_agent", "", "unknown_type"} {
		if got := sc.DefaultExperienceForRequestType(rt); got != "agent-default" {
			t.Fatalf("DefaultExperienceForRequestType(%q) = %q, want agent-default", rt, got)
		}
	}

	// Deep clone isolation.
	cloned := sc.Clone()
	cloned.AgentExperiences.DefaultExperience = "mutated"
	cloned.AgentExperiences.ExperienceNames[0] = "mutated-name"
	if sc.AgentExperiences.DefaultExperience != "agent-default" || sc.AgentExperiences.ExperienceNames[0] != "agent-1" {
		t.Fatalf("Clone() mutation leaked into original: %+v", sc.AgentExperiences)
	}

	// Fallback to AgentExperiences when target group default is empty.
	fbAgent := &AICodeSurfaceConfig{
		ImageGenerationExperiences: &AICodeExperienceGroup{ExperienceNames: []string{"img-only"}},
		AgentExperiences:           &AICodeExperienceGroup{DefaultExperience: "agent-fallback"},
	}
	if got := fbAgent.DefaultExperienceForRequestType("image_gen"); got != "agent-fallback" {
		t.Fatalf("fallback to agent = %q, want agent-fallback", got)
	}

	// Fallback to remaining groups in proto order when agent default is also empty.
	fbProtoOrder := &AICodeSurfaceConfig{
		TieredFlashExperiences:        &AICodeExperienceGroup{DefaultExperience: "flash-default"},
		TieredProExperiences:          &AICodeExperienceGroup{DefaultExperience: "pro-default"},
		AudioTranscriptionExperiences: &AICodeExperienceGroup{DefaultExperience: "audio-default"},
	}
	if got := fbProtoOrder.DefaultExperienceForRequestType("web_search"); got != "flash-default" {
		t.Fatalf("proto order fallback = %q, want flash-default", got)
	}

	var nilSC *AICodeSurfaceConfig
	if !nilSC.IsEmpty() || nilSC.Clone() != nil || nilSC.DefaultExperienceForRequestType("agent") != "" {
		t.Fatal("nil AICodeSurfaceConfig helpers failed")
	}
	var nilGrp *AICodeExperienceGroup
	if !nilGrp.IsEmpty() || nilGrp.Clone() != nil {
		t.Fatal("nil AICodeExperienceGroup helpers failed")
	}
}

func TestAICodeConfigTypedMendelFlags(t *testing.T) {
	const payload = `{
		"experimentConfig": {
			"experimentFlags": [
				{"name": "flag-true", "boolValue": true},
				{"name": "flag-false", "boolValue": false},
				{"name": "flag-str-bool-true", "stringValue": "true"},
				{"name": "flag-str-bool-false", "stringValue": "false"},
				{"name": "flag-int-num", "intValue": 42},
				{"name": "flag-int-str", "intValue": "9223372036854775807"},
				{"name": "flag-str", "stringValue": "tier-pro"},
				{"name": "flag-float", "floatValue": 1.5}
			]
		}
	}`

	cfg, ok := ParseAICodeConfig([]byte(payload))
	if !ok || cfg == nil {
		t.Fatal("ParseAICodeConfig() failed")
	}

	if v, found := cfg.BoolFlag("flag-true"); !found || !v {
		t.Fatalf("BoolFlag(flag-true) = (%v, %v), want (true, true)", v, found)
	}
	if v, found := cfg.BoolFlag("flag-false"); !found || v {
		t.Fatalf("BoolFlag(flag-false) = (%v, %v), want (false, true)", v, found)
	}
	if v, found := cfg.BoolFlag("flag-str-bool-true"); !found || !v {
		t.Fatalf("BoolFlag(flag-str-bool-true) = (%v, %v), want (true, true)", v, found)
	}
	if v, found := cfg.BoolFlag("flag-str-bool-false"); !found || v {
		t.Fatalf("BoolFlag(flag-str-bool-false) = (%v, %v), want (false, true)", v, found)
	}
	if _, found := cfg.BoolFlag("flag-str"); found {
		t.Fatal("BoolFlag(flag-str) should return false for non-boolean string")
	}
	if _, found := cfg.BoolFlag("missing"); found {
		t.Fatal("BoolFlag(missing) should return false")
	}

	if v, found := cfg.IntFlag("flag-int-num"); !found || v != 42 {
		t.Fatalf("IntFlag(flag-int-num) = (%d, %v), want (42, true)", v, found)
	}
	if v, found := cfg.IntFlag("flag-int-str"); !found || v != 9223372036854775807 {
		t.Fatalf("IntFlag(flag-int-str) = (%d, %v), want (9223372036854775807, true)", v, found)
	}
	if _, found := cfg.IntFlag("missing"); found {
		t.Fatal("IntFlag(missing) should return false")
	}

	if v, found := cfg.StringFlag("flag-str"); !found || v != "tier-pro" {
		t.Fatalf("StringFlag(flag-str) = (%q, %v), want (tier-pro, true)", v, found)
	}
	if _, found := cfg.StringFlag("flag-true"); found {
		t.Fatal("StringFlag(flag-true) should return false")
	}

	cfg.SetBoolFlag("flag-false", true)
	if v, found := cfg.BoolFlag("flag-false"); !found || !v {
		t.Fatalf("SetBoolFlag override failed: (%v, %v)", v, found)
	}
	cfg.SetBoolFlag("new-flag", false)
	if v, found := cfg.BoolFlag("new-flag"); !found || v {
		t.Fatalf("SetBoolFlag append failed: (%v, %v)", v, found)
	}

	// SetBoolFlag must clear all scalar and list oneof fields when replacing an existing flag.
	floatVal := 3.14
	intVal := int64(99)
	strVal := "old-val"
	cfg.ExperimentFlags = append(cfg.ExperimentFlags, AICodeExperimentFlag{
		Name:            "list-flag",
		FloatValue:      &floatVal,
		IntValue:        &intVal,
		StringValue:     &strVal,
		Int32ListValue:  []int32{1, 2},
		Int64ListValue:  []int64{3, 4},
		StringListValue: []string{"a", "b"},
	})
	cfg.SetBoolFlag("list-flag", true)
	var replacedFlag *AICodeExperimentFlag
	for i := range cfg.ExperimentFlags {
		if cfg.ExperimentFlags[i].Name == "list-flag" {
			replacedFlag = &cfg.ExperimentFlags[i]
			break
		}
	}
	if replacedFlag == nil || replacedFlag.BoolValue == nil || !*replacedFlag.BoolValue {
		t.Fatalf("SetBoolFlag did not set BoolValue on list-flag: %+v", replacedFlag)
	}
	if replacedFlag.FloatValue != nil || replacedFlag.IntValue != nil || replacedFlag.StringValue != nil ||
		len(replacedFlag.Int32ListValue) != 0 || len(replacedFlag.Int64ListValue) != 0 || len(replacedFlag.StringListValue) != 0 {
		t.Fatalf("SetBoolFlag left stale oneof fields on list-flag: %+v", replacedFlag)
	}

	boolMap := cfg.ExperimentBoolFlags()
	if len(boolMap) != 6 || !boolMap["flag-true"] || !boolMap["flag-false"] || !boolMap["flag-str-bool-true"] || boolMap["flag-str-bool-false"] || boolMap["new-flag"] || !boolMap["list-flag"] {
		t.Fatalf("unexpected ExperimentBoolFlags(): %+v", boolMap)
	}
	if _, hasStr := boolMap["flag-str"]; hasStr {
		t.Fatal("ExperimentBoolFlags() must not include non-boolean string flags")
	}
	boolMap["flag-true"] = false
	if fresh := cfg.ExperimentBoolFlags(); !fresh["flag-true"] {
		t.Fatal("ExperimentBoolFlags() must return a freshly allocated map")
	}

	emptyCfg := &AICodeConfigResponse{}
	if got := emptyCfg.ExperimentBoolFlags(); got != nil {
		t.Fatalf("empty ExperimentBoolFlags() = %+v, want nil", got)
	}
}

func TestFetchAICodeQuotaStatusUsesOverriddenEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name, base, target, parent string
		wantStatus                 AntigravityProbeStatus
	}{
		{"business override", AntigravityAICodeBaseURL, antigravity.BusinessAICodeAPIEndpoint, "projects/quota-project", AntigravityProbeStatusSuccess},
		{"consumer override", antigravity.BusinessAICodeAPIEndpoint, AntigravityAICodeBaseURL, "", AntigravityProbeStatusTransientError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.URL.Scheme+"://"+req.URL.Host != tc.target || req.URL.Path != "/custom" || req.URL.Query().Get("fixed") != "1" || req.URL.Query().Get("parent") != tc.parent {
					t.Fatalf("unexpected quota URL %s", req.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"overageInfo":{"enabled":true}}`))}, nil
			})}
			_, status, err := FetchAICodeQuotaStatus(t.Context(), AICodeProbeRequest{
				AccessToken: "fixture", HTTPClient: client, QuotaProject: "quota-project",
				BaseURL: tc.base, EndpointURL: tc.target + "/custom?fixed=1",
			})
			if status != tc.wantStatus || (err == nil) != (status == AntigravityProbeStatusSuccess) {
				t.Fatalf("quota status = %v, error = %v", status, err)
			}
		})
	}
}

func TestAntigravityRPCDenialDetails(t *testing.T) {
	const expired = `{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}`
	for _, tc := range []struct {
		name, body, policy string
		untyped            bool
		want               AntigravityProbeStatus
	}{
		{"only expired", `{"error":{"details":[` + expired + `]}}`, "", false, AntigravityProbeStatusUnauthorized},
		{"additional legacy denial", `{"error":{"details":[` + expired + `,{"reason":"USER_DISABLED"}]}}`, "", true, AntigravityProbeStatusForbidden},
		{"policy in later response", `[{"error":{"details":[` + expired + `]}},{"response":{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"paId":" approval "}}]}}}]`, "approval", false, AntigravityProbeStatusForbidden},
		{"snake case policy", `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":"approval"}}]}}`, "approval", false, AntigravityProbeStatusForbidden},
		{"untyped policy metadata is ignored", `{"error":{"details":[{"reason":"AI_POLICY_REQUIRED","metadata":{"pa_id":"untrusted"}}]}}`, "", true, AntigravityProbeStatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			rpc, ok := ParseAntigravityRPCError(body)
			if !ok || !rpc.HasStrictDenial || rpc.HasUntypedDenial != tc.untyped || rpc.PolicyApprovalID != tc.policy {
				t.Fatalf("incorrect denial details: %+v", rpc)
			}
			if got := ClassifyAntigravityAICodeProbe(http.StatusUnauthorized, rpc, ok, body); got != tc.want {
				t.Fatalf("status = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFetchAICodeQuotaStatusBusinessParentAndStringInt64Credits(t *testing.T) {
	t.Run("businessaicode sends bare X-Goog-User-Project and binds the project in the path while parsing business schema", func(t *testing.T) {
		cases := []struct {
			name            string
			baseURL         string
			authMode        string
			quotaProject    string
			wantUserProject string
			wantPath        string
			wantTier        string
		}{
			{name: "business enterprise bare project", baseURL: antigravity.BusinessAICodeAPIEndpoint, authMode: "business_licensed_enterprise", quotaProject: "my-project", wantUserProject: "my-project", wantPath: "/v1beta/projects/my-project/locations/europe:fetchQuotaStatus", wantTier: "enterprise-tier"},
			{name: "business enterprise already prefixed", baseURL: antigravity.BusinessAICodeAPIEndpoint, authMode: "business_licensed_enterprise", quotaProject: "projects/my-project", wantUserProject: "my-project", wantPath: "/v1beta/projects/my-project/locations/europe:fetchQuotaStatus", wantTier: "enterprise-tier"},
			{name: "business paygo omits X-Goog-User-Project", baseURL: antigravity.BusinessAICodeAPIEndpoint, authMode: "business_agent_platform_paygo", quotaProject: "my-project", wantUserProject: "", wantPath: "/v1beta/projects/my-project/locations/europe:fetchQuotaStatus", wantTier: "enterprise-tier"},
			{name: "business consumer omits X-Goog-User-Project", baseURL: antigravity.BusinessAICodeAPIEndpoint, authMode: "personal_consumer", quotaProject: "my-project", wantUserProject: "", wantPath: "/v1beta/projects/my-project/locations/europe:fetchQuotaStatus", wantTier: "enterprise-tier"},
			{name: "business unspecified auth_mode omits X-Goog-User-Project", baseURL: antigravity.BusinessAICodeAPIEndpoint, authMode: "", quotaProject: "my-project", wantUserProject: "", wantPath: "/v1beta/projects/my-project/locations/europe:fetchQuotaStatus", wantTier: "enterprise-tier"},
			{name: "business empty quota project", baseURL: antigravity.BusinessAICodeAPIEndpoint, authMode: "business_licensed_enterprise", quotaProject: "", wantUserProject: "", wantPath: "/v1beta:fetchQuotaStatus", wantTier: "enterprise-tier"},
			{name: "business prefix only", baseURL: antigravity.BusinessAICodeAPIEndpoint, authMode: "business_licensed_enterprise", quotaProject: "projects/", wantUserProject: "", wantPath: "/v1beta:fetchQuotaStatus", wantTier: "enterprise-tier"},
			{name: "personal aicode omits parent and strips prefix", baseURL: antigravity.AICodeAPIEndpoint, authMode: "personal_consumer", quotaProject: "projects/my-project", wantUserProject: "my-project", wantPath: "/v1alpha:fetchQuotaStatus"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var seenPath, seenTier, seenUserProject string
				seenParentQuery := false
				client := &http.Client{
					Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
						seenPath = req.URL.Path
						seenTier = req.URL.Query().Get("entitlement.userTier")
						seenParentQuery = req.URL.Query().Has("parent")
						seenUserProject = req.Header.Get("X-Goog-User-Project")
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body: io.NopCloser(strings.NewReader(`{
								"groups": [
									{
										"displayName": "Enterprise Models",
										"description": "Shared enterprise pool",
										"buckets": [
											{
												"bucketId": "biz-frac",
												"displayName": "Pro Rolling",
												"description": "5h rolling window",
												"window": "5h",
												"remainingFraction": 0.625,
												"disabled": false,
												"resetTime": "2026-11-28T05:00:00Z"
											},
											{
												"bucketId": "biz-zero-frac",
												"displayName": "Exhausted Pool",
												"window": "1h",
												"remainingFraction": 0,
												"disabled": true,
												"resetTime": "2026-11-28T01:00:00Z"
											},
											{
												"bucketId": "biz-amount",
												"displayName": "Daily Allowance",
												"description": "Fixed count bucket",
												"window": "24h",
												"remainingAmount": "1250",
												"disabled": false,
												"resetTime": "2026-11-29T00:00:00Z"
											}
										]
									}
								],
								"description": "Business organization quota",
								"overageInfo": {"enabled": true}
							}`)),
						}, nil
					}),
				}
				resp, status, errFetch := FetchAICodeQuotaStatus(context.Background(), AICodeProbeRequest{
					BaseURL:         tc.baseURL,
					AuthMode:        tc.authMode,
					AccessToken:     "tok",
					QuotaProject:    tc.quotaProject,
					UserTier:        "enterprise-tier",
					LicenseLocation: "europe",
					HTTPClient:      client,
				})
				if errFetch != nil || status != AntigravityProbeStatusSuccess {
					t.Fatalf("FetchAICodeQuotaStatus = (status=%v, err=%v)", status, errFetch)
				}
				if seenUserProject != tc.wantUserProject {
					t.Fatalf("X-Goog-User-Project = %q, want %q", seenUserProject, tc.wantUserProject)
				}
				if seenPath != tc.wantPath {
					t.Fatalf("path = %q, want %q", seenPath, tc.wantPath)
				}
				if seenTier != tc.wantTier {
					t.Fatalf("entitlement.userTier = %q, want %q", seenTier, tc.wantTier)
				}
				if seenParentQuery {
					t.Fatal("parent query parameter sent; Business AICode binds the project in the path")
				}
				if resp.Description != "Business organization quota" {
					t.Fatalf("Description = %q, want Business organization quota", resp.Description)
				}
				if resp.OverageInfo == nil || !resp.OverageInfo.Enabled {
					t.Fatalf("OverageInfo = %+v, want Enabled=true", resp.OverageInfo)
				}
				if len(resp.Groups) != 1 || resp.Groups[0].DisplayName != "Enterprise Models" || resp.Groups[0].Description != "Shared enterprise pool" {
					t.Fatalf("unexpected business Groups: %+v", resp.Groups)
				}
				buckets := resp.Groups[0].Buckets
				if len(buckets) != 3 {
					t.Fatalf("len(Buckets) = %d, want 3", len(buckets))
				}
				if buckets[0].BucketID != "biz-frac" || buckets[0].Window != "5h" || !buckets[0].HasRemainingFraction || buckets[0].RemainingFraction != 0.625 || buckets[0].RemainingAmount != nil || buckets[0].Disabled || buckets[0].ResetTime != "2026-11-28T05:00:00Z" {
					t.Fatalf("unexpected fraction bucket: %+v", buckets[0])
				}
				if buckets[1].BucketID != "biz-zero-frac" || buckets[1].Window != "1h" || !buckets[1].HasRemainingFraction || buckets[1].RemainingFraction != 0 || buckets[1].RemainingAmount != nil || !buckets[1].Disabled {
					t.Fatalf("unexpected zero-fraction bucket: %+v", buckets[1])
				}
				if buckets[2].BucketID != "biz-amount" || buckets[2].Window != "24h" || buckets[2].HasRemainingFraction || buckets[2].RemainingFraction != 0 || buckets[2].RemainingAmount == nil || *buckets[2].RemainingAmount != 1250 || buckets[2].ResetTime != "2026-11-29T00:00:00Z" {
					t.Fatalf("unexpected remainingAmount bucket: %+v", buckets[2])
				}
			})
		}
	})

	t.Run("consumer availableCredits parses string and numeric int64 amounts", func(t *testing.T) {
		resp, ok := ParseAICodeQuotaStatus([]byte(`{
			"availableCredits": [
				{"creditType": "GOOGLE_ONE_AI", "creditAmount": "500", "minimumUsableCreditAmount": "25"},
				{"creditType": "GOOGLE_ONE_AI", "creditAmount": 750, "minimumUsableCreditAmount": 15}
			]
		}`))
		if !ok || len(resp.AvailableCredits) != 2 {
			t.Fatalf("ParseAICodeQuotaStatus = (ok=%v, credits=%+v)", ok, resp)
		}
		if resp.AvailableCredits[0].CreditAmount != 500 || resp.AvailableCredits[0].MinimumUsableCreditAmt != 25 {
			t.Fatalf("string credits parsed incorrectly: %+v", resp.AvailableCredits[0])
		}
		if resp.AvailableCredits[1].CreditAmount != 750 || resp.AvailableCredits[1].MinimumUsableCreditAmt != 15 {
			t.Fatalf("numeric credits parsed incorrectly: %+v", resp.AvailableCredits[1])
		}
	})

	t.Run("consumer available_credits supports full snake_case fields", func(t *testing.T) {
		const payload = `{"available_credits":[{"credit_type":"GOOGLE_ONE_AI","credit_amount":"500","minimum_usable_credit_amount":"25"}]}`
		resp, ok := ParseAICodeQuotaStatus([]byte(payload))
		if !ok || resp == nil || len(resp.AvailableCredits) != 1 {
			t.Fatalf("ParseAICodeQuotaStatus(snake_case) = (ok=%v, resp=%+v), want 1 credit", ok, resp)
		}
		got := resp.AvailableCredits[0]
		if got.CreditType != "GOOGLE_ONE_AI" || got.CreditAmount != 500 || got.MinimumUsableCreditAmt != 25 {
			t.Fatalf("snake_case credit = %+v, want GOOGLE_ONE_AI / 500 / 25", got)
		}
	})

	t.Run("availableCredits distinguishes missing or null from explicitly invalid amounts", func(t *testing.T) {
		missingResp, okMissing := ParseAICodeQuotaStatus([]byte(`{
			"availableCredits": [
				{"creditType": "GOOGLE_ONE_AI"},
				{"creditType": "GOOGLE_ONE_AI", "creditAmount": null, "minimumUsableCreditAmount": null}
			]
		}`))
		if !okMissing || missingResp == nil || len(missingResp.AvailableCredits) != 2 {
			t.Fatalf("missing/null credit fields = (ok=%v, resp=%+v), want 2 zero-default credits", okMissing, missingResp)
		}
		for i, credit := range missingResp.AvailableCredits {
			if credit.CreditType != "GOOGLE_ONE_AI" || credit.CreditAmount != 0 || credit.MinimumUsableCreditAmt != 0 {
				t.Fatalf("credit[%d] = %+v, want zero amounts", i, credit)
			}
		}

		invalidPayloads := []struct {
			name    string
			payload string
		}{
			{name: "fractional creditAmount", payload: `{"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":12.5}]}`},
			{name: "overflow creditAmount string", payload: `{"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"9223372036854775808"}]}`},
			{name: "non-numeric creditAmount", payload: `{"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"bad"}]}`},
			{name: "empty creditAmount string", payload: `{"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":""}]}`},
			{name: "fractional minimumUsableCreditAmount", payload: `{"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":100,"minimumUsableCreditAmount":1.5}]}`},
			{name: "invalid snake_case credit_amount", payload: `{"available_credits":[{"credit_type":"GOOGLE_ONE_AI","credit_amount":12.5}]}`},
			{name: "invalid snake_case minimum_usable_credit_amount", payload: `{"available_credits":[{"credit_type":"GOOGLE_ONE_AI","credit_amount":"500","minimum_usable_credit_amount":"bad"}]}`},
		}
		for _, tc := range invalidPayloads {
			t.Run(tc.name, func(t *testing.T) {
				if resp, ok := ParseAICodeQuotaStatus([]byte(tc.payload)); ok || resp != nil {
					t.Fatalf("ParseAICodeQuotaStatus(%s) = (resp=%+v, ok=%v), want (nil, false)", tc.payload, resp, ok)
				}
				client := &http.Client{
					Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(tc.payload)),
						}, nil
					}),
				}
				if resp, status, errFetch := FetchAICodeQuotaStatus(context.Background(), AICodeProbeRequest{
					AccessToken: "tok",
					HTTPClient:  client,
				}); errFetch == nil || resp != nil || status != AntigravityProbeStatusTransientError {
					t.Fatalf("FetchAICodeQuotaStatus(%s) = (resp=%+v, status=%v, err=%v), want TransientError and non-nil error", tc.payload, resp, status, errFetch)
				}
			})
		}
	})
}

func TestClaimAICodeBankedQuotaResetProbe(t *testing.T) {
	t.Run("POST /v1alpha:claimBankedQuotaReset parses QuotaSummary and sends headers", func(t *testing.T) {
		var seenMethod, seenURL, seenAuth, seenProj, seenUA, seenAPIClient, seenCT, seenBody string
		client := &http.Client{
			Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
				seenMethod = req.Method
				seenURL = req.URL.String()
				seenAuth = req.Header.Get("Authorization")
				seenProj = req.Header.Get("X-Goog-User-Project")
				seenUA = req.Header.Get("User-Agent")
				seenAPIClient = req.Header.Get("X-Goog-Api-Client")
				seenCT = req.Header.Get("Content-Type")
				raw, _ := io.ReadAll(req.Body)
				seenBody = string(raw)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{
						"quotaSummary": {
							"description": "Updated quota",
							"groups": [
								{"displayName": "Pro", "buckets": [{"bucketId": "b1", "remainingFraction": 1.0}]}
							],
							"bankedResets": [
								{"resetId": "rst-1", "claimable": false, "remainingCount": 1, "bucketIds": ["b1"]}
							]
						}
					}`)),
				}, nil
			}),
		}

		resp, status, errClaim := ClaimAICodeBankedQuotaReset(context.Background(), AICodeProbeRequest{
			AccessToken:  "aicode-claim-tok",
			QuotaProject: "qp-claim-1",
			HTTPClient:   client,
		}, "rst-1", "req-claim-1")
		if errClaim != nil || status != AntigravityProbeStatusSuccess {
			t.Fatalf("ClaimAICodeBankedQuotaReset = (status=%v, err=%v)", status, errClaim)
		}
		if seenMethod != http.MethodPost || seenURL != "https://aicode.googleapis.com/v1alpha:claimBankedQuotaReset" {
			t.Fatalf("request = %s %s", seenMethod, seenURL)
		}
		if seenAuth != "Bearer aicode-claim-tok" || seenProj != "qp-claim-1" || seenCT != "application/json" {
			t.Fatalf("headers: auth=%q proj=%q ct=%q", seenAuth, seenProj, seenCT)
		}
		if !strings.HasPrefix(seenUA, "antigravity/hub/") || !strings.HasPrefix(seenAPIClient, "gl-go/") {
			t.Fatalf("client headers: ua=%q apiClient=%q", seenUA, seenAPIClient)
		}
		if !strings.Contains(seenBody, `"resetId":"rst-1"`) || !strings.Contains(seenBody, `"requestId":"req-claim-1"`) {
			t.Fatalf("unexpected request body: %s", seenBody)
		}
		if resp == nil || resp.QuotaSummary == nil || resp.QuotaSummary.Description != "Updated quota" || len(resp.QuotaSummary.Groups) != 1 || len(resp.QuotaSummary.BankedResets) != 1 {
			t.Fatalf("unexpected claim response: %+v", resp)
		}
	})
}

func TestParseGoogleInBandRPCErrorAndHTTP200Detection(t *testing.T) {
	cases := []struct {
		name             string
		body             string
		wantStatus       AntigravityProbeStatus
		wantAICodeStatus AntigravityProbeStatus
	}{
		{
			name:       "object 401 UNAUTHENTICATED",
			body:       `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"invalid token"}}`,
			wantStatus: AntigravityProbeStatusUnauthorized,
		},
		{
			name:       "array-wrapped 403 PERMISSION_DENIED on HTTP 200 stays Forbidden (not backend 403 fallback)",
			body:       `[{"error":{"code":403,"status":"PERMISSION_DENIED","message":"forbidden"}}]`,
			wantStatus: AntigravityProbeStatusForbidden,
		},
		{
			name:       "array-wrapped 403 TOS_VIOLATION",
			body:       `[{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}]`,
			wantStatus: AntigravityProbeStatusForbidden,
		},
		{
			name:       "array-wrapped 403 ACCESS_TOKEN_SCOPE_INSUFFICIENT",
			body:       `[{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}]`,
			wantStatus: AntigravityProbeStatusScopeInsufficient,
		},
		{
			name:       "object 429 RESOURCE_EXHAUSTED",
			body:       `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota exceeded"}}`,
			wantStatus: AntigravityProbeStatusRateLimited,
		},
		{
			name:       "object 500 INTERNAL",
			body:       `{"error":{"code":500,"status":"INTERNAL","message":"backend error"}}`,
			wantStatus: AntigravityProbeStatusError,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, ok := parseGoogleInBandRPCError([]byte(tc.body))
			if !ok {
				t.Fatalf("parseGoogleInBandRPCError(%s) ok = false, want true", tc.body)
			}

			client := &http.Client{
				Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tc.body)),
					}, nil
				}),
			}

			wantAICode := tc.wantAICodeStatus
			if wantAICode == 0 {
				wantAICode = tc.wantStatus
			}

			// 1. doAICodeProbeGET (via FetchAICodeConfig)
			if _, gotStatus, errCfg := FetchAICodeConfig(context.Background(), AICodeProbeRequest{
				AccessToken: "tok",
				HTTPClient:  client,
			}); errCfg == nil || gotStatus != wantAICode {
				t.Fatalf("FetchAICodeConfig HTTP 200 in-band error = (status=%v, err=%v), want status=%v and non-nil err", gotStatus, errCfg, wantAICode)
			}

			// 2. ClaimAICodeBankedQuotaReset
			if _, gotStatus, errClaim := ClaimAICodeBankedQuotaReset(context.Background(), AICodeProbeRequest{
				AccessToken: "tok",
				HTTPClient:  client,
			}, "rst-1", ""); errClaim == nil || gotStatus != wantAICode {
				t.Fatalf("ClaimAICodeBankedQuotaReset HTTP 200 in-band error = (status=%v, err=%v), want status=%v and non-nil err", gotStatus, errClaim, wantAICode)
			}

			// 3. FetchAntigravityAvailableModels
			origDefault := http.DefaultTransport
			http.DefaultTransport = aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			})
			defer func() { http.DefaultTransport = origDefault }()

			_, gotModelsStatus := FetchAntigravityAvailableModels(context.Background(), AntigravityModelProbeRequest{
				BaseURLs:    []string{"https://daily-cloudcode-pa.googleapis.com"},
				AccessToken: "tok",
			})
			if gotModelsStatus != tc.wantStatus {
				t.Fatalf("FetchAntigravityAvailableModels HTTP 200 in-band error status = %v, want %v", gotModelsStatus, tc.wantStatus)
			}
		})
	}

	t.Run("normal payload is not treated as RPC error", func(t *testing.T) {
		if _, _, _, ok := parseGoogleInBandRPCError([]byte(`{"models":{}}`)); ok {
			t.Fatal("valid models payload falsely detected as RPC error")
		}
	})

	t.Run("HTTP 200 with only ACCESS_TOKEN_SCOPE_INSUFFICIENT details falls back to 403", func(t *testing.T) {
		const scopeOnlyBody = `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`
		client := &http.Client{
			Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(scopeOnlyBody)),
				}, nil
			}),
		}
		_, status, errCfg := FetchAICodeConfig(context.Background(), AICodeProbeRequest{
			AccessToken: "tok",
			HTTPClient:  client,
		})
		if status != AntigravityProbeStatusScopeInsufficient {
			t.Fatalf("status = %v, want ScopeInsufficient", status)
		}
		var httpErr *antigravity.HTTPStatusError
		if !errors.As(errCfg, &httpErr) || httpErr.StatusCode() != http.StatusForbidden {
			t.Fatalf("err = %v, want *HTTPStatusError 403", errCfg)
		}
	})

	t.Run("HTTP 400 with ACCESS_TOKEN_SCOPE_INSUFFICIENT preserves 400 while reporting ScopeInsufficient", func(t *testing.T) {
		const errBody = `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"insufficient scopes","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`
		client := &http.Client{
			Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(errBody)),
				}, nil
			}),
		}
		_, status, errCfg := FetchAICodeConfig(context.Background(), AICodeProbeRequest{
			AccessToken: "tok",
			HTTPClient:  client,
		})
		if status != AntigravityProbeStatusScopeInsufficient {
			t.Fatalf("status = %v, want ScopeInsufficient", status)
		}
		var httpErr *antigravity.HTTPStatusError
		if !errors.As(errCfg, &httpErr) || httpErr.StatusCode() != http.StatusBadRequest {
			t.Fatalf("err = %v, want *HTTPStatusError with preserved status 400 (not 403)", errCfg)
		}

		// Non-2xx HTTP 400 with ACCESS_TOKEN_SCOPE_INSUFFICIENT also preserves HTTP 400
		// even when the JSON body has only details and no explicit code/status.
		for _, body := range []string{errBody, `{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`} {
			http400Client := &http.Client{
				Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusBadRequest,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				}),
			}
			_, status400, err400 := FetchAICodeConfig(context.Background(), AICodeProbeRequest{
				AccessToken: "tok",
				HTTPClient:  http400Client,
			})
			if status400 != AntigravityProbeStatusScopeInsufficient {
				t.Fatalf("HTTP 400 (%s) status = %v, want ScopeInsufficient", body, status400)
			}
			var httpErr400 *antigravity.HTTPStatusError
			if !errors.As(err400, &httpErr400) || httpErr400.StatusCode() != http.StatusBadRequest {
				t.Fatalf("HTTP 400 (%s) err = %v, want *HTTPStatusError 400", body, err400)
			}
		}
	})

	t.Run("HTTP 200 canonical RPC 5/NOT_FOUND maps to 404", func(t *testing.T) {
		const notFoundBody = `{"error":{"code":5,"status":"NOT_FOUND","message":"quota resource missing"}}`
		client := &http.Client{
			Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(notFoundBody)),
				}, nil
			}),
		}
		_, status, errQuota := FetchAICodeQuotaStatus(context.Background(), AICodeProbeRequest{
			AccessToken: "tok",
			HTTPClient:  client,
		})
		if status != AntigravityProbeStatusError {
			t.Fatalf("status = %v, want Error", status)
		}
		var httpErr *antigravity.HTTPStatusError
		if !errors.As(errQuota, &httpErr) || httpErr.StatusCode() != http.StatusNotFound {
			t.Fatalf("err = %v, want *HTTPStatusError 404", errQuota)
		}
	})

	t.Run("in-band RPC error Message is concise and bounded while Body retains full payload", func(t *testing.T) {
		longMsg := strings.Repeat("upstream failure detail ", 30)
		padding := strings.Repeat("x", 16<<10)
		rawBody := `{"error":{"code":14,"status":"UNAVAILABLE","message":"` + longMsg + `","details":[{"blob":"` + padding + `"}]}}`
		client := &http.Client{
			Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(rawBody)),
				}, nil
			}),
		}
		_, status, errCfg := FetchAICodeConfig(context.Background(), AICodeProbeRequest{
			AccessToken: "tok",
			HTTPClient:  client,
		})
		if status != AntigravityProbeStatusError {
			t.Fatalf("status = %v, want Error", status)
		}
		var httpErr *antigravity.HTTPStatusError
		if !errors.As(errCfg, &httpErr) || httpErr.StatusCode() != http.StatusServiceUnavailable {
			t.Fatalf("err = %v, want *HTTPStatusError 503", errCfg)
		}
		if len(httpErr.Error()) > 512 {
			t.Fatalf("in-band error Message too large (%d bytes), must not embed raw body", len(httpErr.Error()))
		}
		if !utf8.ValidString(httpErr.Error()) {
			t.Fatalf("in-band error Message is invalid UTF-8: %q", httpErr.Error())
		}
		if !strings.Contains(httpErr.Error(), "code=14") || !strings.Contains(httpErr.Error(), "status=UNAVAILABLE") {
			t.Fatalf("in-band error Message missing code/status: %q", httpErr.Error())
		}
		if string(httpErr.ResponseBody()) != rawBody {
			t.Fatalf("ResponseBody length = %d, want full %d bytes", len(httpErr.ResponseBody()), len(rawBody))
		}
	})
}

func TestMapGoogleRPCErrorToHTTPCodeCompleteMapping(t *testing.T) {
	canonicalCases := []struct {
		code     int
		status   string
		wantHTTP int
	}{
		{code: 1, status: "CANCELLED", wantHTTP: 499},
		{code: 2, status: "UNKNOWN", wantHTTP: http.StatusInternalServerError},
		{code: 3, status: "INVALID_ARGUMENT", wantHTTP: http.StatusBadRequest},
		{code: 4, status: "DEADLINE_EXCEEDED", wantHTTP: http.StatusGatewayTimeout},
		{code: 5, status: "NOT_FOUND", wantHTTP: http.StatusNotFound},
		{code: 6, status: "ALREADY_EXISTS", wantHTTP: http.StatusConflict},
		{code: 7, status: "PERMISSION_DENIED", wantHTTP: http.StatusForbidden},
		{code: 8, status: "RESOURCE_EXHAUSTED", wantHTTP: http.StatusTooManyRequests},
		{code: 9, status: "FAILED_PRECONDITION", wantHTTP: http.StatusBadRequest},
		{code: 10, status: "ABORTED", wantHTTP: http.StatusConflict},
		{code: 11, status: "OUT_OF_RANGE", wantHTTP: http.StatusBadRequest},
		{code: 12, status: "UNIMPLEMENTED", wantHTTP: http.StatusNotImplemented},
		{code: 13, status: "INTERNAL", wantHTTP: http.StatusInternalServerError},
		{code: 14, status: "UNAVAILABLE", wantHTTP: http.StatusServiceUnavailable},
		{code: 15, status: "DATA_LOSS", wantHTTP: http.StatusInternalServerError},
		{code: 16, status: "UNAUTHENTICATED", wantHTTP: http.StatusUnauthorized},
	}
	for _, tc := range canonicalCases {
		for _, isScope := range []bool{false, true} {
			if got := mapGoogleRPCErrorToHTTPCode(tc.code, "", isScope); got != tc.wantHTTP {
				t.Fatalf("mapGoogleRPCErrorToHTTPCode(%d, %q, %v) = %d, want %d", tc.code, "", isScope, got, tc.wantHTTP)
			}
			if got := mapGoogleRPCErrorToHTTPCode(0, tc.status, isScope); got != tc.wantHTTP {
				t.Fatalf("mapGoogleRPCErrorToHTTPCode(0, %q, %v) = %d, want %d", tc.status, isScope, got, tc.wantHTTP)
			}
		}
	}

	for _, explicit := range []int{400, 401, 403, 404, 429, 500, 503} {
		if got := mapGoogleRPCErrorToHTTPCode(explicit, "PERMISSION_DENIED", true); got != explicit {
			t.Fatalf("mapGoogleRPCErrorToHTTPCode(%d, PERMISSION_DENIED, true) = %d, want preserved %d", explicit, got, explicit)
		}
	}

	if got := mapGoogleRPCErrorToHTTPCode(0, "", true); got != http.StatusForbidden {
		t.Fatalf("mapGoogleRPCErrorToHTTPCode(0, %q, true) = %d, want 403", "", got)
	}
	if got := mapGoogleRPCErrorToHTTPCode(0, "", false); got != http.StatusBadGateway {
		t.Fatalf("mapGoogleRPCErrorToHTTPCode(0, %q, false) = %d, want 502", "", got)
	}
}

func TestParseOJSONInt64ExactBoundsAndFractions(t *testing.T) {
	pairedValidCases := []struct {
		name string
		raw  string
		want int64
	}{
		{name: "zero", raw: "0", want: 0},
		{name: "negative zero", raw: "-0", want: 0},
		{name: "negative zero decimal", raw: "-0.0", want: 0},
		{name: "exact decimal 100.0", raw: "100.0", want: 100},
		{name: "exact negative decimal", raw: "-12.0", want: -12},
		{name: "exact scientific integer 1.5e2", raw: "1.5e2", want: 150},
		{name: "exact scientific uppercase plus", raw: "1.5E+2", want: 150},
		{name: "exact scientific negative exponent", raw: "1500e-2", want: 15},
		{name: "max int64", raw: "9223372036854775807", want: math.MaxInt64},
		{name: "min int64", raw: "-9223372036854775808", want: math.MinInt64},
		{name: "max int64 decimal point zero", raw: "9223372036854775807.0", want: math.MaxInt64},
		{name: "min int64 decimal point zero", raw: "-9223372036854775808.0", want: math.MinInt64},
	}
	for _, tc := range pairedValidCases {
		t.Run("valid/number/"+tc.name, func(t *testing.T) {
			payload := `{"v":` + tc.raw + `}`
			got, ok := parseOJSONInt64(ojson.Parse(payload).Get("v"))
			if !ok || got != tc.want {
				t.Fatalf("parseOJSONInt64(%s) = (%d, %v), want (%d, true)", payload, got, ok, tc.want)
			}
		})
		t.Run("valid/string/"+tc.name, func(t *testing.T) {
			payload := `{"v":"` + tc.raw + `"}`
			got, ok := parseOJSONInt64(ojson.Parse(payload).Get("v"))
			if !ok || got != tc.want {
				t.Fatalf("parseOJSONInt64(%s) = (%d, %v), want (%d, true)", payload, got, ok, tc.want)
			}
		})
	}

	pairedInvalidCases := []struct {
		name string
		raw  string
	}{
		{name: "positive fractional", raw: "12.5"},
		{name: "negative fractional", raw: "-12.5"},
		{name: "small fractional", raw: "0.1"},
		{name: "scientific fractional", raw: "1.5e0"},
		{name: "negative exponent fractional", raw: "1e-1"},
		{name: "overflow max+1", raw: "9223372036854775808"},
		{name: "underflow min-1", raw: "-9223372036854775809"},
		{name: "overflow max+1 decimal", raw: "9223372036854775808.0"},
		{name: "overflow scientific 1e19", raw: "1e19"},
		{name: "overflow huge exponent", raw: "1e100"},
	}
	for _, tc := range pairedInvalidCases {
		t.Run("invalid/number/"+tc.name, func(t *testing.T) {
			payload := `{"v":` + tc.raw + `}`
			got, ok := parseOJSONInt64(ojson.Parse(payload).Get("v"))
			if ok || got != 0 {
				t.Fatalf("parseOJSONInt64(%s) = (%d, %v), want (0, false)", payload, got, ok)
			}
		})
		t.Run("invalid/string/"+tc.name, func(t *testing.T) {
			payload := `{"v":"` + tc.raw + `"}`
			got, ok := parseOJSONInt64(ojson.Parse(payload).Get("v"))
			if ok || got != 0 {
				t.Fatalf("parseOJSONInt64(%s) = (%d, %v), want (0, false)", payload, got, ok)
			}
		})
	}

	extraInvalidCases := []struct {
		name string
		json string
	}{
		{name: "NaN string", json: `{"v":"NaN"}`},
		{name: "Inf string", json: `{"v":"Inf"}`},
		{name: "negative Inf string", json: `{"v":"-Inf"}`},
		{name: "Infinity string", json: `{"v":"Infinity"}`},
		{name: "leading plus string", json: `{"v":"+100"}`},
		{name: "leading zero scientific string", json: `{"v":"01e2"}`},
		{name: "double zero string", json: `{"v":"00"}`},
		{name: "negative leading zero string", json: `{"v":"-01"}`},
		{name: "leading zero decimal string", json: `{"v":"01.0"}`},
		{name: "surrounding whitespace scientific string", json: `{"v":" 1e2 "}`},
		{name: "leading whitespace string", json: `{"v":" 100"}`},
		{name: "trailing whitespace string", json: `{"v":"100 "}`},
		{name: "rational slash string", json: `{"v":"2/1"}`},
		{name: "garbage string", json: `{"v":"bad"}`},
		{name: "empty string", json: `{"v":""}`},
		{name: "null value", json: `{"v":null}`},
		{name: "bool value", json: `{"v":true}`},
	}
	for _, tc := range extraInvalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			got, ok := parseOJSONInt64(ojson.Parse(tc.json).Get("v"))
			if ok || got != 0 {
				t.Fatalf("parseOJSONInt64(%s) = (%d, %v), want (0, false)", tc.json, got, ok)
			}
		})
	}
}

func TestParseAICodeConfigRejectsConflictingDuplicateBoolFlags(t *testing.T) {
	conflicting := []struct {
		name    string
		payload string
	}{
		{
			name:    "bool_false_then_true",
			payload: `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-preprod-endpoint","boolValue":false},{"name":"use-aicode-preprod-endpoint","boolValue":true}]}}`,
		},
		{
			name:    "bool_true_then_string_false",
			payload: `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-preprod-endpoint","boolValue":true},{"name":"use-aicode-preprod-endpoint","stringValue":"false"}]}}`,
		},
	}
	for _, tc := range conflicting {
		t.Run(tc.name, func(t *testing.T) {
			if cfg, ok := ParseAICodeConfig([]byte(tc.payload)); ok || cfg != nil {
				t.Fatalf("ParseAICodeConfig(%s) = (%+v, %v), want (nil, false)", tc.name, cfg, ok)
			}
		})
	}

	// Consistent duplicates remain valid and BoolFlag / ExperimentBoolFlags agree.
	consistent := `{"experimentConfig":{"experimentFlags":[{"name":"use-aicode-preprod-endpoint","boolValue":true},{"name":"use-aicode-preprod-endpoint","stringValue":"true"}]}}`
	cfg, ok := ParseAICodeConfig([]byte(consistent))
	if !ok || cfg == nil {
		t.Fatalf("consistent duplicate flags rejected: (%+v, %v)", cfg, ok)
	}
	if val, found := cfg.BoolFlag("use-aicode-preprod-endpoint"); !found || !val {
		t.Fatalf("BoolFlag = (%v, %v), want (true, true)", val, found)
	}
	if got := cfg.ExperimentBoolFlags()["use-aicode-preprod-endpoint"]; !got {
		t.Fatalf("ExperimentBoolFlags = %+v, want use-aicode-preprod-endpoint=true", cfg.ExperimentBoolFlags())
	}
}

func TestParseAICodeConfigAndLicensesRejectMalformedContainers(t *testing.T) {
	malformedConfigs := []struct {
		name    string
		payload string
	}{
		{name: "availableModels_object", payload: `{"availableModels":{}}`},
		{name: "availableModels_non_object_element", payload: `{"availableModels":[42]}`},
		{name: "availableExperiences_object", payload: `{"availableExperiences":{}}`},
		{name: "availableExperiences_non_object_element", payload: `{"availableExperiences":["bad"]}`},
		{name: "experimentConfig_array", payload: `{"experimentConfig":[]}`},
		{name: "experimentFlags_object", payload: `{"experimentConfig":{"experimentFlags":{}}}`},
		{name: "experimentFlags_non_object_element", payload: `{"experimentConfig":{"experimentFlags":[123]}}`},
		{name: "agySurfaceConfig_array", payload: `{"agySurfaceConfig":[]}`},
		{name: "agy_surface_config_string", payload: `{"agy_surface_config":"bad"}`},
	}
	for _, tc := range malformedConfigs {
		t.Run("config/"+tc.name, func(t *testing.T) {
			if cfg, ok := ParseAICodeConfig([]byte(tc.payload)); ok || cfg != nil {
				t.Fatalf("ParseAICodeConfig(%s) = (%+v, %v), want (nil, false)", tc.payload, cfg, ok)
			}
		})
	}

	malformedLicenses := []struct {
		name    string
		payload string
	}{
		{name: "licenses_object", payload: `{"licenses":{}}`},
		{name: "licenses_non_object_element", payload: `{"licenses":[false]}`},
	}
	for _, tc := range malformedLicenses {
		t.Run("licenses/"+tc.name, func(t *testing.T) {
			if lic, ok := ParseAICodeLicenses([]byte(tc.payload)); ok || lic != nil {
				t.Fatalf("ParseAICodeLicenses(%s) = (%+v, %v), want (nil, false)", tc.payload, lic, ok)
			}
		})
	}

	// Explicitly present, non-null, wrong-typed nested fields inside availableExperiences / availableModels must be rejected.
	wrongTypedNested := []struct {
		name    string
		payload string
	}{
		{name: "experience_model_number", payload: `{"availableExperiences":[{"name":"x","model":42}]}`},
		{name: "experience_disabled_string", payload: `{"availableExperiences":[{"name":"x","disabled":"yes"}]}`},
		{name: "experience_name_number", payload: `{"availableExperiences":[{"name":123}]}`},
		{name: "experience_surfaceConfig_string", payload: `{"availableExperiences":[{"name":"x","surfaceConfig":"bad"}]}`},
		{name: "experience_surfaceConfig_disabled_string", payload: `{"availableExperiences":[{"name":"x","surfaceConfig":{"disabled":"yes"}}]}`},
		{name: "experience_model_disabled_number", payload: `{"availableExperiences":[{"name":"x","model":{"modelId":"m","disabled":1}}]}`},
		{name: "availableModels_disabled_number", payload: `{"availableModels":[{"modelName":"m","disabled":123}]}`},
		{name: "availableModels_modelName_number", payload: `{"availableModels":[{"modelName":99}]}`},
		{name: "availableModels_clientModelEnumName_bool", payload: `{"availableModels":[{"modelId":"m","clientModelEnumName":true}]}`},
	}
	for _, tc := range wrongTypedNested {
		t.Run("nested/"+tc.name, func(t *testing.T) {
			if cfg, ok := ParseAICodeConfig([]byte(tc.payload)); ok || cfg != nil {
				t.Fatalf("ParseAICodeConfig(%s) = (%+v, %v), want (nil, false)", tc.payload, cfg, ok)
			}
		})
	}

	// Empty successful responses do not replace a verified catalog.
	if cfg, ok := ParseAICodeConfig([]byte(`{"experimentConfig":null,"availableModels":null,"availableExperiences":[],"agySurfaceConfig":null}`)); ok || cfg != nil {
		t.Fatalf("ParseAICodeConfig(nulls/empty) = (%+v, %v), want invalid", cfg, ok)
	}
	if cfg, ok := ParseAICodeConfig([]byte(`{"availableExperiences":[{"name":"x","model":null,"disabled":true,"surfaceConfig":null}],"availableModels":[{"modelId":"m","disabled":true}]}`)); !ok || cfg == nil {
		t.Fatalf("ParseAICodeConfig(all-disabled/null fields) = (%+v, %v), want valid", cfg, ok)
	}
	if lic, ok := ParseAICodeLicenses([]byte(`{"licenses":null}`)); ok || lic != nil {
		t.Fatalf("ParseAICodeLicenses(null) = (%+v, %v), want invalid", lic, ok)
	}
}

func TestParseAICodeConfigProtoJSONEnumsAndRepeatedArrayElementValidation(t *testing.T) {
	t.Run("accepts numeric and string ProtoJSON modelProvider and enum arrays", func(t *testing.T) {
		payload := `{
			"experimentConfig": {
				"enabledExperimentIds": [101, "202"],
				"experimentFlags": [
					{"name": "list-flag", "int32ListValue": {"values": [1, 2]}, "int64ListValue": {"values": ["3", 4]}, "stringListValue": {"values": ["a", "b"]}}
				]
			},
			"availableModels": [
				{
					"modelId": "gemini-numeric-enums",
					"modelProvider": 1,
					"supportedThinkingLevels": [2, "HIGH", 6],
					"supportedFeatures": [5, "THINKING", 99],
					"agySupportedMimeTypes": ["image/png", "application/pdf"]
				},
				{
					"modelId": "claude-numeric-provider",
					"modelProvider": 2,
					"supportedThinkingLevels": [],
					"supportedFeatures": [],
					"agySupportedMimeTypes": []
				},
				{
					"modelId": "unknown-numeric-provider",
					"modelProvider": 99
				},
				{
					"modelId": "string-provider",
					"modelProvider": "MODEL_PROVIDER_GOOGLE"
				}
			],
			"agySurfaceConfig": {
				"agentExperiences": {"experienceNames": [], "defaultExperience": ""}
			}
		}`
		cfg, ok := ParseAICodeConfig([]byte(payload))
		if !ok || cfg == nil {
			t.Fatalf("ParseAICodeConfig(valid numeric enums) = (%+v, %v), want valid", cfg, ok)
		}
		if len(cfg.AvailableModels) != 4 {
			t.Fatalf("len(AvailableModels) = %d, want 4", len(cfg.AvailableModels))
		}
		m0 := cfg.AvailableModels[0]
		if m0.ModelProvider != "GOOGLE" {
			t.Fatalf("m0.ModelProvider = %q, want GOOGLE", m0.ModelProvider)
		}
		if len(m0.SupportedThinkingLevels) != 3 || m0.SupportedThinkingLevels[0] != "LOW" || m0.SupportedThinkingLevels[1] != "HIGH" || m0.SupportedThinkingLevels[2] != "XHIGH" {
			t.Fatalf("m0.SupportedThinkingLevels = %v, want [LOW HIGH XHIGH]", m0.SupportedThinkingLevels)
		}
		if len(m0.SupportedFeatures) != 3 || m0.SupportedFeatures[0] != "SEARCH_AS_A_TOOL" || m0.SupportedFeatures[1] != "THINKING" || m0.SupportedFeatures[2] != "99" {
			t.Fatalf("m0.SupportedFeatures = %v, want [SEARCH_AS_A_TOOL THINKING 99]", m0.SupportedFeatures)
		}
		if len(m0.AgySupportedMimeTypes) != 2 || m0.AgySupportedMimeTypes[0] != "image/png" || m0.AgySupportedMimeTypes[1] != "application/pdf" {
			t.Fatalf("m0.AgySupportedMimeTypes = %v, want [image/png application/pdf]", m0.AgySupportedMimeTypes)
		}
		if cfg.AvailableModels[1].ModelProvider != "ANTHROPIC" {
			t.Fatalf("m1.ModelProvider = %q, want ANTHROPIC", cfg.AvailableModels[1].ModelProvider)
		}
		if cfg.AvailableModels[2].ModelProvider != "99" {
			t.Fatalf("m2.ModelProvider = %q, want 99", cfg.AvailableModels[2].ModelProvider)
		}
		if cfg.AvailableModels[3].ModelProvider != "MODEL_PROVIDER_GOOGLE" {
			t.Fatalf("m3.ModelProvider = %q, want MODEL_PROVIDER_GOOGLE", cfg.AvailableModels[3].ModelProvider)
		}
		if len(cfg.EnabledExperimentIDs) != 2 || cfg.EnabledExperimentIDs[0] != 101 || cfg.EnabledExperimentIDs[1] != 202 {
			t.Fatalf("EnabledExperimentIDs = %v, want [101 202]", cfg.EnabledExperimentIDs)
		}
		hints := MergeAICodeConfigIntoCapabilityHints(AntigravityModelCapabilityHints{}, cfg, nil, false)
		if _, hasSearch := hints.WebSearchModelIDs["gemini-numeric-enums"]; !hasSearch {
			t.Fatalf("numeric supportedFeatures [5] should populate WebSearchModelIDs: %+v", hints.WebSearchModelIDs)
		}
	})

	t.Run("rejects invalid modelProvider and invalid repeated array elements", func(t *testing.T) {
		invalidCases := []struct {
			name    string
			payload string
		}{
			{name: "modelProvider_bool", payload: `{"availableModels":[{"modelId":"m","modelProvider":true}]}`},
			{name: "modelProvider_object", payload: `{"availableModels":[{"modelId":"m","modelProvider":{}}]}`},
			{name: "modelProvider_array", payload: `{"availableModels":[{"modelId":"m","modelProvider":[]}]}`},
			{name: "modelProvider_fractional", payload: `{"availableModels":[{"modelId":"m","modelProvider":1.5}]}`},
			{name: "modelProvider_int32_overflow", payload: `{"availableModels":[{"modelId":"m","modelProvider":999999999999}]}`},
			{name: "agySupportedMimeTypes_object_elem", payload: `{"availableModels":[{"agySupportedMimeTypes":[{}]}]}`},
			{name: "agySupportedMimeTypes_number_elem", payload: `{"availableModels":[{"agySupportedMimeTypes":[42]}]}`},
			{name: "agySupportedMimeTypes_null_elem", payload: `{"availableModels":[{"agySupportedMimeTypes":[null]}]}`},
			{name: "agySupportedMimeTypes_bool_elem", payload: `{"availableModels":[{"agySupportedMimeTypes":[true]}]}`},
			{name: "experience_model_agySupportedMimeTypes_number_elem", payload: `{"availableExperiences":[{"name":"exp","model":{"modelId":"m","agySupportedMimeTypes":[42]}}]}`},
			{name: "supportedThinkingLevels_object_elem", payload: `{"availableModels":[{"supportedThinkingLevels":[{}]}]}`},
			{name: "supportedThinkingLevels_bool_elem", payload: `{"availableModels":[{"supportedThinkingLevels":[true]}]}`},
			{name: "supportedThinkingLevels_null_elem", payload: `{"availableModels":[{"supportedThinkingLevels":[null]}]}`},
			{name: "supportedThinkingLevels_fractional_elem", payload: `{"availableModels":[{"supportedThinkingLevels":[1.5]}]}`},
			{name: "supportedFeatures_object_elem", payload: `{"availableModels":[{"supportedFeatures":[{}]}]}`},
			{name: "supportedFeatures_bool_elem", payload: `{"availableModels":[{"supportedFeatures":[true]}]}`},
			{name: "supportedFeatures_null_elem", payload: `{"availableModels":[{"supportedFeatures":[null]}]}`},
			{name: "supportedFeatures_fractional_elem", payload: `{"availableModels":[{"supportedFeatures":[1.5]}]}`},
			{name: "enabledExperimentIds_object_elem", payload: `{"experimentConfig":{"enabledExperimentIds":[{}]}}`},
			{name: "enabledExperimentIds_bool_elem", payload: `{"experimentConfig":{"enabledExperimentIds":[true]}}`},
			{name: "enabledExperimentIds_null_elem", payload: `{"experimentConfig":{"enabledExperimentIds":[null]}}`},
			{name: "enabledExperimentIds_fractional_elem", payload: `{"experimentConfig":{"enabledExperimentIds":[1.5]}}`},
			{name: "enabledExperimentIds_non_numeric_string_elem", payload: `{"experimentConfig":{"enabledExperimentIds":["bad"]}}`},
			{name: "enabledExperimentIds_int32_overflow", payload: `{"experimentConfig":{"enabledExperimentIds":[999999999999]}}`},
			{name: "flag_stringListValue_number_elem", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","stringListValue":{"values":[42]}}]}}`},
			{name: "flag_stringListValue_object_elem", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","stringListValue":{"values":[{}]}}]}}`},
			{name: "flag_stringListValue_null_elem", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","stringListValue":{"values":[null]}}]}}`},
			{name: "flag_stringListValue_bool_elem", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","stringListValue":{"values":[true]}}]}}`},
			{name: "flag_stringListValue_not_object", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","stringListValue":"bad"}]}}`},
			{name: "flag_int32ListValue_fractional_elem", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","int32ListValue":{"values":[1.5]}}]}}`},
			{name: "flag_int64ListValue_object_elem", payload: `{"experimentConfig":{"experimentFlags":[{"name":"f","int64ListValue":{"values":[{}]}}]}}`},
			{name: "surfaceConfig_agent_experienceNames_object_elem", payload: `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":[{}]}}}`},
			{name: "surfaceConfig_agent_experienceNames_number_elem", payload: `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":[42]}}}`},
			{name: "surfaceConfig_agent_experienceNames_null_elem", payload: `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":[null]}}}`},
			{name: "surfaceConfig_agent_experienceNames_bool_elem", payload: `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":[true]}}}`},
			{name: "surfaceConfig_agent_experienceNames_not_array", payload: `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":"bad"}}}`},
			{name: "surfaceConfig_agent_defaultExperience_number", payload: `{"agySurfaceConfig":{"agentExperiences":{"defaultExperience":42}}}`},
			{name: "surfaceConfig_group_not_object", payload: `{"agySurfaceConfig":{"webSearchExperiences":42}}`},
			{name: "surfaceConfig_snake_experience_names_number_elem", payload: `{"agy_surface_config":{"web_search_experiences":{"experience_names":[42]}}}`},
		}
		for _, tc := range invalidCases {
			t.Run(tc.name, func(t *testing.T) {
				if cfg, ok := ParseAICodeConfig([]byte(tc.payload)); ok || cfg != nil {
					t.Fatalf("ParseAICodeConfig(%s) = (%+v, %v), want (nil, false)", tc.payload, cfg, ok)
				}
			})
		}
	})
}

func TestParseAICodeConfigSnakeCaseAndCamelCaseParity(t *testing.T) {
	t.Run("rejects malformed snake_case and mixed camelCase/snake_case fields identically", func(t *testing.T) {
		invalidPayloads := []struct {
			name    string
			payload string
		}{
			{name: "snake_available_models_bad_mime_elem", payload: `{"available_models":[{"agy_supported_mime_types":[{}]}]}`},
			{name: "camel_availableModels_snake_bad_mime_elem", payload: `{"availableModels":[{"agy_supported_mime_types":[{}]}]}`},
			{name: "snake_bad_mime_hiding_behind_valid_camel", payload: `{"availableModels":[{"agySupportedMimeTypes":["image/png"],"agy_supported_mime_types":[{}]}]}`},
			{name: "snake_available_models_hiding_behind_valid_camel", payload: `{"availableModels":[{"modelId":"m1"}],"available_models":[{"agy_supported_mime_types":[{}]}]}`},
			{name: "snake_model_provider_bool", payload: `{"available_models":[{"model_name":"m1","model_provider":true}]}`},
			{name: "snake_model_name_number", payload: `{"available_models":[{"model_name":99}]}`},
			{name: "snake_model_id_number", payload: `{"available_models":[{"model_id":99}]}`},
			{name: "snake_client_model_enum_name_bool", payload: `{"available_models":[{"model_name":"m1","client_model_enum_name":true}]}`},
			{name: "snake_supported_features_fractional", payload: `{"available_models":[{"model_name":"m1","supported_features":[1.5]}]}`},
			{name: "snake_supported_thinking_levels_object", payload: `{"available_models":[{"model_name":"m1","supported_thinking_levels":[{}]}]}`},
			{name: "snake_supports_adaptive_thinking_string", payload: `{"available_models":[{"model_name":"m1","supports_adaptive_thinking":"yes"}]}`},
			{name: "snake_supports_thought_circulation_number", payload: `{"available_models":[{"model_name":"m1","supports_thought_circulation":1}]}`},
			{name: "snake_supports_deferred_tool_loading_array", payload: `{"available_models":[{"model_name":"m1","supports_deferred_tool_loading":[]}]}`},
			{name: "snake_available_experiences_not_array", payload: `{"available_experiences":{}}`},
			{name: "snake_experience_surface_config_not_object", payload: `{"available_experiences":[{"name":"e","surface_config":"bad"}]}`},
			{name: "snake_experience_client_model_enum_name_number", payload: `{"available_experiences":[{"name":"e","client_model_enum_name":123}]}`},
			{name: "snake_experiment_config_not_object", payload: `{"experiment_config":[]}`},
			{name: "snake_enabled_experiment_ids_fractional", payload: `{"experiment_config":{"enabled_experiment_ids":[1.5]}}`},
			{name: "snake_experiment_flags_not_array", payload: `{"experiment_config":{"experiment_flags":{}}}`},
			{name: "snake_flag_bool_value_object", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","bool_value":{}}]}}`},
			{name: "snake_flag_int_value_fractional", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","int_value":1.5}]}}`},
			{name: "snake_flag_int32_value_overflow", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","int32_value":999999999999}]}}`},
			{name: "snake_flag_int64_value_object", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","int64_value":{}}]}}`},
			{name: "snake_flag_float_value_object", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","float_value":{}}]}}`},
			{name: "snake_flag_string_value_number", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","string_value":42}]}}`},
			{name: "snake_flag_int32_list_value_fractional", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","int32_list_value":{"values":[1.5]}}]}}`},
			{name: "snake_flag_int64_list_value_object", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","int64_list_value":{"values":[{}]}}]}}`},
			{name: "snake_flag_string_list_value_number", payload: `{"experiment_config":{"experiment_flags":[{"name":"f","string_list_value":{"values":[42]}}]}}`},
		}
		for _, tc := range invalidPayloads {
			t.Run(tc.name, func(t *testing.T) {
				if cfg, ok := ParseAICodeConfig([]byte(tc.payload)); ok || cfg != nil {
					t.Fatalf("ParseAICodeConfig(%s) = (%+v, %v), want (nil, false)", tc.payload, cfg, ok)
				}
			})
		}
	})

	t.Run("snake_case available_models with model_name populates WebSearchModelIDs identically to camelCase", func(t *testing.T) {
		snakePayload := `{"available_models":[{"model_name":"m1","model_provider":1,"supported_features":[5],"agy_supported_mime_types":["image/png"]}]}`
		camelPayload := `{"availableModels":[{"modelName":"m1","modelProvider":1,"supportedFeatures":[5],"agySupportedMimeTypes":["image/png"]}]}`

		for _, tc := range []struct {
			name    string
			payload string
		}{
			{name: "snake_case", payload: snakePayload},
			{name: "camelCase", payload: camelPayload},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg, ok := ParseAICodeConfig([]byte(tc.payload))
				if !ok || cfg == nil {
					t.Fatalf("ParseAICodeConfig(%s) = (%+v, %v), want valid", tc.name, cfg, ok)
				}
				if len(cfg.AvailableModels) != 1 {
					t.Fatalf("len(AvailableModels) = %d, want 1", len(cfg.AvailableModels))
				}
				m := cfg.AvailableModels[0]
				if m.ModelID != "m1" || m.ModelProvider != "GOOGLE" {
					t.Fatalf("model = %+v, want ModelID=m1 ModelProvider=GOOGLE", m)
				}
				if len(m.SupportedFeatures) != 1 || m.SupportedFeatures[0] != "SEARCH_AS_A_TOOL" {
					t.Fatalf("SupportedFeatures = %v, want [SEARCH_AS_A_TOOL]", m.SupportedFeatures)
				}
				if len(m.AgySupportedMimeTypes) != 1 || m.AgySupportedMimeTypes[0] != "image/png" {
					t.Fatalf("AgySupportedMimeTypes = %v, want [image/png]", m.AgySupportedMimeTypes)
				}

				hints := MergeAICodeConfigIntoCapabilityHints(AntigravityModelCapabilityHints{}, cfg, nil, true)
				if _, hasModel := hints.ModelIDs["m1"]; !hasModel {
					t.Fatalf("ModelIDs missing m1: %+v", hints.ModelIDs)
				}
				if _, hasSearch := hints.WebSearchModelIDs["m1"]; !hasSearch {
					t.Fatalf("WebSearchModelIDs missing m1: %+v", hints.WebSearchModelIDs)
				}
			})
		}
	})

	t.Run("full snake_case config fields match camelCase behavior", func(t *testing.T) {
		snakePayload := `{
			"experiment_config": {
				"enabled_experiment_ids": [101, "202"],
				"experiment_flags": [
					{"name": "use-aicode-jetski-endpoint", "bool_value": true},
					{"name": "flag-int", "int_value": 11},
					{"name": "flag-int32", "int32_value": 22},
					{"name": "flag-int64", "int64_value": "33"},
					{"name": "flag-float", "float_value": 2.5},
					{"name": "flag-str", "string_value": "hello"},
					{"name": "flag-lists", "int32_list_value": {"values": [1, 2]}, "int64_list_value": {"values": ["3", 4]}, "string_list_value": {"values": ["x", "y"]}}
				]
			},
			"available_experiences": [
				{
					"name": "exp-snake",
					"client_model_enum_name": "MODEL_TOP_ENUM",
					"surface_config": {"client_model_enum_name": "MODEL_SC_ENUM", "disabled": false},
					"model": {
						"model_id": "m-exp",
						"model_provider": 1,
						"supported_thinking_levels": [2, 4],
						"supported_features": [5],
						"supports_adaptive_thinking": true,
						"supports_thought_circulation": true,
						"supports_deferred_tool_loading": true
					}
				}
			]
		}`
		cfg, ok := ParseAICodeConfig([]byte(snakePayload))
		if !ok || cfg == nil {
			t.Fatalf("ParseAICodeConfig(full snake_case) = (%+v, %v), want valid", cfg, ok)
		}
		if len(cfg.EnabledExperimentIDs) != 2 || cfg.EnabledExperimentIDs[0] != 101 || cfg.EnabledExperimentIDs[1] != 202 {
			t.Fatalf("EnabledExperimentIDs = %v, want [101 202]", cfg.EnabledExperimentIDs)
		}
		if val, found := cfg.BoolFlag("use-aicode-jetski-endpoint"); !found || !val {
			t.Fatalf("BoolFlag(use-aicode-jetski-endpoint) = (%v, %v), want (true, true)", val, found)
		}
		if len(cfg.ExperimentFlags) != 7 {
			t.Fatalf("len(ExperimentFlags) = %d, want 7", len(cfg.ExperimentFlags))
		}
		if cfg.ExperimentFlags[1].IntValue == nil || *cfg.ExperimentFlags[1].IntValue != 11 {
			t.Fatalf("int_value = %v, want 11", cfg.ExperimentFlags[1].IntValue)
		}
		if cfg.ExperimentFlags[2].IntValue == nil || *cfg.ExperimentFlags[2].IntValue != 22 {
			t.Fatalf("int32_value = %v, want 22", cfg.ExperimentFlags[2].IntValue)
		}
		if cfg.ExperimentFlags[3].IntValue == nil || *cfg.ExperimentFlags[3].IntValue != 33 {
			t.Fatalf("int64_value = %v, want 33", cfg.ExperimentFlags[3].IntValue)
		}
		if cfg.ExperimentFlags[4].FloatValue == nil || *cfg.ExperimentFlags[4].FloatValue != 2.5 {
			t.Fatalf("float_value = %v, want 2.5", cfg.ExperimentFlags[4].FloatValue)
		}
		if cfg.ExperimentFlags[5].StringValue == nil || *cfg.ExperimentFlags[5].StringValue != "hello" {
			t.Fatalf("string_value = %v, want hello", cfg.ExperimentFlags[5].StringValue)
		}
		if len(cfg.ExperimentFlags[6].Int32ListValue) != 2 || len(cfg.ExperimentFlags[6].Int64ListValue) != 2 || len(cfg.ExperimentFlags[6].StringListValue) != 2 {
			t.Fatalf("list flag = %+v, want 2 elements in each list", cfg.ExperimentFlags[6])
		}
		hints := MergeAICodeConfigIntoCapabilityHints(AntigravityModelCapabilityHints{}, cfg, nil, true)
		if hints.AICodeExperiences["m-exp"] != "exp-snake" {
			t.Fatalf("AICodeExperiences = %+v, want m-exp->exp-snake", hints.AICodeExperiences)
		}
		if hints.ModelEnums["m-exp"] != "MODEL_SC_ENUM" {
			t.Fatalf("ModelEnums = %+v, want m-exp->MODEL_SC_ENUM", hints.ModelEnums)
		}
		if _, okSearch := hints.WebSearchModelIDs["m-exp"]; !okSearch {
			t.Fatalf("WebSearchModelIDs missing m-exp: %+v", hints.WebSearchModelIDs)
		}
		if _, okAdaptive := hints.AdaptiveThinkingModelIDs["m-exp"]; !okAdaptive {
			t.Fatalf("AdaptiveThinkingModelIDs missing m-exp: %+v", hints.AdaptiveThinkingModelIDs)
		}
		if _, okCirc := hints.ThoughtCirculationModelIDs["m-exp"]; !okCirc {
			t.Fatalf("ThoughtCirculationModelIDs missing m-exp: %+v", hints.ThoughtCirculationModelIDs)
		}
		if _, okDef := hints.DeferredToolLoadingModelIDs["m-exp"]; !okDef {
			t.Fatalf("DeferredToolLoadingModelIDs missing m-exp: %+v", hints.DeferredToolLoadingModelIDs)
		}
	})

	t.Run("enforces int32 bounds on inputTokenLimit/input_token_limit and outputTokenLimit/output_token_limit", func(t *testing.T) {
		acceptedCases := []struct {
			name       string
			payload    string
			wantInput  int
			wantOutput int
		}{
			{
				name:       "camelCase_max_int32",
				payload:    `{"availableModels":[{"modelId":"m-camel","inputTokenLimit":2147483647,"outputTokenLimit":2147483647}]}`,
				wantInput:  math.MaxInt32,
				wantOutput: math.MaxInt32,
			},
			{
				name:       "snake_case_max_int32",
				payload:    `{"available_models":[{"model_id":"m-snake","input_token_limit":2147483647,"output_token_limit":2147483647}]}`,
				wantInput:  math.MaxInt32,
				wantOutput: math.MaxInt32,
			},
		}
		for _, tc := range acceptedCases {
			t.Run("accept/"+tc.name, func(t *testing.T) {
				cfg, ok := ParseAICodeConfig([]byte(tc.payload))
				if !ok || cfg == nil || len(cfg.AvailableModels) != 1 {
					t.Fatalf("ParseAICodeConfig(%s) = (%+v, %v), want valid single model", tc.payload, cfg, ok)
				}
				m := cfg.AvailableModels[0]
				if m.InputTokenLimit != tc.wantInput || m.OutputTokenLimit != tc.wantOutput {
					t.Fatalf("limits = (input=%d, output=%d), want (%d, %d)", m.InputTokenLimit, m.OutputTokenLimit, tc.wantInput, tc.wantOutput)
				}
			})
		}

		rejectedCases := []struct {
			name    string
			payload string
		}{
			{name: "camelCase_inputTokenLimit_max_int32_plus_1", payload: `{"availableModels":[{"modelId":"m","inputTokenLimit":2147483648}]}`},
			{name: "camelCase_outputTokenLimit_max_int32_plus_1", payload: `{"availableModels":[{"modelId":"m","outputTokenLimit":2147483648}]}`},
			{name: "snake_case_input_token_limit_max_int32_plus_1", payload: `{"available_models":[{"model_id":"m","input_token_limit":2147483648}]}`},
			{name: "snake_case_output_token_limit_max_int32_plus_1", payload: `{"available_models":[{"model_id":"m","output_token_limit":2147483648}]}`},
			{name: "camelCase_inputTokenLimit_string_max_int32_plus_1", payload: `{"availableModels":[{"modelId":"m","inputTokenLimit":"2147483648"}]}`},
			{name: "snake_case_output_token_limit_string_max_int32_plus_1", payload: `{"available_models":[{"model_id":"m","output_token_limit":"2147483648"}]}`},
			{name: "snake_case_overflow_hiding_behind_valid_camelCase", payload: `{"availableModels":[{"modelId":"m","inputTokenLimit":1024,"input_token_limit":2147483648}]}`},
		}
		for _, tc := range rejectedCases {
			t.Run("reject/"+tc.name, func(t *testing.T) {
				if cfg, ok := ParseAICodeConfig([]byte(tc.payload)); ok || cfg != nil {
					t.Fatalf("ParseAICodeConfig(%s) = (%+v, %v), want (nil, false)", tc.payload, cfg, ok)
				}
			})
		}
	})
}

func TestAICodeHub2360ControlPlaneRequiredFieldsCatalogGatesAnd403Classification(t *testing.T) {
	t.Run("FetchAICodeLicenses requires non-empty userTier", func(t *testing.T) {
		for _, body := range []string{`{"licenses":[]}`, `{"licenses":[{"tierDisplayName":"Pro"}]}`, `{}`} {
			client := &http.Client{
				Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				}),
			}
			resp, status, errFetch := FetchAICodeLicenses(context.Background(), AICodeProbeRequest{
				AccessToken: "tok",
				HTTPClient:  client,
			})
			if errFetch == nil || resp != nil || status == AntigravityProbeStatusSuccess {
				t.Fatalf("FetchAICodeLicenses(%s) = (resp=%+v, status=%v, err=%v), want error", body, resp, status, errFetch)
			}
		}
	})

	t.Run("FetchAICodeQuotaStatus requires quotaSummary on consumer response without business buckets", func(t *testing.T) {
		for _, body := range []string{
			`{}`,
			`{"availableCredits":[{"creditType":"GOOGLE_ONE_AI","creditAmount":"100"}]}`,
		} {
			client := &http.Client{
				Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				}),
			}
			resp, status, errFetch := FetchAICodeQuotaStatus(context.Background(), AICodeProbeRequest{
				AccessToken: "tok",
				HTTPClient:  client,
			})
			if errFetch == nil || resp != nil || status == AntigravityProbeStatusSuccess {
				t.Fatalf("FetchAICodeQuotaStatus(consumer %s) = (resp=%+v, status=%v, err=%v), want missing quotaSummary error", body, resp, status, errFetch)
			}
		}
	})

	t.Run("ValidateAICodeConfigCatalog and BuildAICodeCatalogHints enforce all 4 Hub 2.36.0 gates", func(t *testing.T) {
		gateCases := []struct {
			name    string
			payload string
			wantErr bool
		}{
			{
				name: "gate1_missing_agySurfaceConfig",
				payload: `{
					"availableExperiences": [
						{"name": "exp-agent", "model": {"modelId": "gemini-4-carbon-high"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M660"}}
					]
				}`,
				wantErr: true,
			},
			{
				name: "gate2_empty_availableExperiences",
				payload: `{
					"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-agent"], "defaultExperience": "exp-agent"}},
					"availableExperiences": []
				}`,
				wantErr: true,
			},
			{
				name: "gate3_zero_experiences_with_surfaceConfig",
				payload: `{
					"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-agent"], "defaultExperience": "exp-agent"}},
					"availableExperiences": [
						{"name": "exp-agent", "model": {"modelId": "gemini-4-carbon-high"}}
					]
				}`,
				wantErr: true,
			},
			{
				name: "gate4_unknown_or_unspecified_model_enum",
				payload: `{
					"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-agent"], "defaultExperience": "exp-agent"}},
					"availableExperiences": [
						{"name": "exp-agent", "model": {"modelId": "gemini-4-carbon-high"}, "surfaceConfig": {"clientModelEnumName": "MODEL_UNSPECIFIED"}}
					]
				}`,
				wantErr: true,
			},
			{
				name: "gate4_agent_experience_disabled",
				payload: `{
					"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-agent"], "defaultExperience": "exp-agent"}},
					"availableExperiences": [
						{"name": "exp-agent", "model": {"modelId": "gemini-4-carbon-high"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M660", "disabled": true}}
					]
				}`,
				wantErr: true,
			},
			{
				name: "all_4_gates_pass",
				payload: `{
					"agySurfaceConfig": {"agentExperiences": {"experienceNames": ["exp-agent"], "defaultExperience": "exp-agent"}},
					"availableExperiences": [
						{"name": "exp-agent", "model": {"modelId": "gemini-4-carbon-high"}, "surfaceConfig": {"clientModelEnumName": "MODEL_PLACEHOLDER_M660", "disabled": false}}
					]
				}`,
				wantErr: false,
			},
		}
		for _, tc := range gateCases {
			t.Run(tc.name, func(t *testing.T) {
				cfg, ok := ParseAICodeConfig([]byte(tc.payload))
				if !ok || cfg == nil {
					t.Fatalf("ParseAICodeConfig(%s) failed", tc.name)
				}
				errVal := ValidateAICodeConfigCatalog(cfg)
				if (errVal != nil) != tc.wantErr {
					t.Fatalf("ValidateAICodeConfigCatalog(%s) err = %v, wantErr = %v", tc.name, errVal, tc.wantErr)
				}
				hints, errBuild := BuildAICodeCatalogHints(cfg, nil)
				if (errBuild != nil) != tc.wantErr {
					t.Fatalf("BuildAICodeCatalogHints(%s) err = %v, wantErr = %v", tc.name, errBuild, tc.wantErr)
				}
				if !tc.wantErr {
					if _, hasModel := hints.ModelIDs["gemini-4-carbon-high"]; !hasModel {
						t.Fatalf("BuildAICodeCatalogHints missing gemini-4-carbon-high: %+v", hints.ModelIDs)
					}
				}
			})
		}
	})

	t.Run("403 LOCATION_NOT_ELIGIBLE and zero-ErrorInfo PERMISSION_DENIED are not classified as Forbidden ban", func(t *testing.T) {
		cases := []struct {
			name       string
			body       string
			wantStatus AntigravityProbeStatus
		}{
			{
				name:       "location_not_eligible",
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`,
				wantStatus: AntigravityProbeStatusLocationNotEligible,
			},
			{
				name:       "zero_errorinfo_permission_denied",
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"backend denied"}}`,
				wantStatus: AntigravityProbeStatusBackendPermissionDenied,
			},
			{
				name:       "tos_violation_stays_forbidden",
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`,
				wantStatus: AntigravityProbeStatusForbidden,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				client := &http.Client{
					Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: http.StatusForbidden,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(tc.body)),
						}, nil
					}),
				}
				_, status, errFetch := FetchAICodeConfig(context.Background(), AICodeProbeRequest{
					AccessToken: "tok",
					HTTPClient:  client,
				})
				if errFetch == nil || status != tc.wantStatus {
					t.Fatalf("FetchAICodeConfig(%s) = (status=%v, err=%v), want status=%v", tc.name, status, errFetch, tc.wantStatus)
				}
			})
		}
	})

	t.Run("doAICodeProbeRequest omits X-Goog-User-Project per Hub 2.36.0 rules", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			authMode string
			baseURL  string
			wantHdr  string
		}{
			{name: "paygo", authMode: "business_agent_platform_paygo", baseURL: antigravity.AICodeAPIEndpoint, wantHdr: ""},
			{name: "enterprise_cloudcode_pa", authMode: "business_licensed_enterprise", baseURL: "https://daily-cloudcode-pa.googleapis.com", wantHdr: ""},
			{name: "rep_googleapis", authMode: "", baseURL: "https://us-central1.rep.googleapis.com", wantHdr: ""},
			{name: "aiplatform", authMode: "", baseURL: "https://aiplatform.googleapis.com", wantHdr: ""},
		} {
			var seenProj string
			client := &http.Client{
				Transport: aicodeProbeRoundTripper(func(req *http.Request) (*http.Response, error) {
					seenProj = req.Header.Get("X-Goog-User-Project")
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"licenses":[{"userTier":"g1-pro-tier"}]}`)),
					}, nil
				}),
			}
			_, _, _ = FetchAICodeLicenses(context.Background(), AICodeProbeRequest{
				BaseURL:      tc.baseURL,
				AccessToken:  "tok",
				QuotaProject: "proj-1",
				AuthMode:     tc.authMode,
				HTTPClient:   client,
			})
			if seenProj != tc.wantHdr {
				t.Fatalf("%s X-Goog-User-Project = %q, want %q", tc.name, seenProj, tc.wantHdr)
			}
		}
	})

	t.Run("Gate 4 validates MODEL_ enum structure, FetchAICodeLicenses enforces string userTier, and FetchAICodeQuotaStatus requires non-empty buckets", func(t *testing.T) {
		// A well-formed enum does not need to exist in an older descriptor.
		for _, goodEnum := range []string{"MODEL_PLACEHOLDER_M18", "MODEL_GEMINI_2_5_FLASH", "MODEL_CLAUDE_SONNET_4_6", "MODEL_GEMINI_9_FLASH", "MODEL_PLACEHOLDER_M9999"} {
			payload := `{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-a"]}},"availableExperiences":[{"name":"exp-a","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"` + goodEnum + `"}}]}`
			cfg, ok := ParseAICodeConfig([]byte(payload))
			if !ok || cfg == nil {
				t.Fatalf("ParseAICodeConfig(%s) failed", goodEnum)
			}
			if errVal := ValidateAICodeConfigCatalog(cfg); errVal != nil {
				t.Fatalf("ValidateAICodeConfigCatalog(%s) = %v, want nil", goodEnum, errVal)
			}
		}
		for _, badEnum := range []string{
			"MODEL_UNSPECIFIED",
			"MODEL_",
			"MODEL_FUTURE-DASH",
			"MODEL_FUTURE.lower",
			"MODEL_FUTURE_模型",
			"MODEL_PLACEHOLDER_m18",
			"model_placeholder_m18",
			" MODEL_PLACEHOLDER_M18 ",
			"MODEL_PLACEHOLDER_M18 ",
			" MODEL_PLACEHOLDER_M18",
			`\tMODEL_PLACEHOLDER_M18\n`,
			" MODEL_GEMINI_2_5_FLASH ",
		} {
			for _, payload := range []string{
				`{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-a"]}},"availableExperiences":[{"name":"exp-a","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{"clientModelEnumName":"` + badEnum + `"}}]}`,
				`{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-a"]}},"availableExperiences":[{"name":"exp-a","model":{"modelId":"gemini-3-flash"},"surface_config":{"client_model_enum_name":"` + badEnum + `"}}]}`,
				`{"agySurfaceConfig":{"agentExperiences":{"experienceNames":["exp-a"]}},"availableExperiences":[{"name":"exp-a","client_model_enum_name":"` + badEnum + `","model":{"modelId":"gemini-3-flash"},"surfaceConfig":{}}]}`,
			} {
				cfg, ok := ParseAICodeConfig([]byte(payload))
				if !ok || cfg == nil {
					t.Fatalf("ParseAICodeConfig(%q) failed", badEnum)
				}
				if errVal := ValidateAICodeConfigCatalog(cfg); errVal == nil {
					t.Fatalf("ValidateAICodeConfigCatalog(%q) = nil, want error (payload=%s)", badEnum, payload)
				}
			}
		}

		// FetchAICodeLicenses must reject non-string or blank userTier.
		for _, badLic := range []string{`{"licenses":[{"userTier":123}]}`, `{"licenses":[{"userTier":"   "}]}`, `{"licenses":[{"userTier":true}]}`} {
			client := &http.Client{
				Transport: aicodeProbeRoundTripper(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(badLic)),
					}, nil
				}),
			}
			if _, status, errLic := FetchAICodeLicenses(context.Background(), AICodeProbeRequest{AccessToken: "tok", HTTPClient: client}); errLic == nil || status != AntigravityProbeStatusTransientError {
				t.Fatalf("FetchAICodeLicenses(%s) = (status=%v, err=%v), want TransientError", badLic, status, errLic)
			}
		}

		// FetchAICodeQuotaStatus must reject groups with zero buckets when quotaSummary is absent.
		emptyGroupsClient := &http.Client{
			Transport: aicodeProbeRoundTripper(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"groups":[{"displayName":"empty","buckets":[]}]}`)),
				}, nil
			}),
		}
		if _, status, errQ := FetchAICodeQuotaStatus(context.Background(), AICodeProbeRequest{AccessToken: "tok", HTTPClient: emptyGroupsClient}); errQ == nil || status != AntigravityProbeStatusTransientError {
			t.Fatalf("FetchAICodeQuotaStatus(empty buckets) = (status=%v, err=%v), want TransientError", status, errQ)
		}
	})

	t.Run("ClassifyAntigravityAICodeProbe enforces strict 06 §19.3 and structured-reason precedence", func(t *testing.T) {
		cases := []struct {
			name       string
			httpStatus int
			body       string
			want       AntigravityProbeStatus
		}{
			{
				name:       "strict_denial_overrides_quoted_scope_and_location",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE"}]}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "hard_billing_g1_credits_after_location_not_eligible_wins",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INSUFFICIENT_G1_CREDITS_BALANCE"}]}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "hard_billing_enterprise_quota_after_location_not_eligible_wins",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED"}]}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_400_zero_errorinfo_permission_denied_is_not_backend_permission_denied",
				httpStatus: http.StatusBadRequest,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"bad request"}}`,
				want:       AntigravityProbeStatusError,
			},
			{
				name:       "http_403_blank_status_is_not_backend_permission_denied",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":403,"message":"denied without status"}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_200_inband_code_7_zero_errorinfo_permission_denied_is_not_backend_permission_denied",
				httpStatus: http.StatusOK,
				body:       `{"error":{"code":7,"status":"PERMISSION_DENIED","message":"backend denied"}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_403_lowercase_permission_denied_is_not_backend_permission_denied",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":403,"status":"permission_denied","message":"lowercase"}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_403_padded_permission_denied_is_not_backend_permission_denied",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":403,"status":" PERMISSION_DENIED ","message":"padded"}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_403_account_suspended_beats_scope_insufficient",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_SUSPENDED"}]}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_403_prepaid_balance_exceeded_beats_scope_insufficient",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"PREPAID_BALANCE_EXCEEDED"}]}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_403_non_errorinfo_invalid_scope_ignored_and_falls_back",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","reason":"INVALID_SCOPE"}]}}`,
				want:       AntigravityProbeStatusBackendPermissionDenied,
			},
			{
				name:       "http_200_inband_code_13_permission_denied_is_not_backend_permission_denied",
				httpStatus: http.StatusOK,
				body:       `{"error":{"code":13,"status":"PERMISSION_DENIED","message":"internal"}}`,
				want:       AntigravityProbeStatusError,
			},
			{
				name:       "http_403_debuginfo_detail_scope_text_ignored_and_falls_back",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"@type":"type.googleapis.com/google.rpc.DebugInfo","detail":"backend trace: ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				want:       AntigravityProbeStatusBackendPermissionDenied,
			},
			{
				name:       "http_403_gemini_enterprise_quota_exceeded_beats_scope_insufficient",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"GEMINI_ENTERPRISE_USER_QUOTA_EXCEEDED"}]}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_403_project_disabled_beats_scope_insufficient",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"PROJECT_DISABLED"}]}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_429_account_suspended_is_strict_denial_not_rate_limit",
				httpStatus: http.StatusTooManyRequests,
				body:       `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_SUSPENDED"}]}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_429_prepaid_balance_exceeded_is_strict_denial_not_rate_limit",
				httpStatus: http.StatusTooManyRequests,
				body:       `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"PREPAID_BALANCE_EXCEEDED"}]}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_200_inband_resource_exhausted_account_suspended_is_strict_denial",
				httpStatus: http.StatusOK,
				body:       `{"error":{"code":8,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCOUNT_SUSPENDED"}]}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_200_inband_429_insufficient_credits_is_strict_denial",
				httpStatus: http.StatusOK,
				body:       `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INSUFFICIENT_CREDITS"}]}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_429_plain_resource_exhausted_remains_rate_limited",
				httpStatus: http.StatusTooManyRequests,
				body:       `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota temporarily exhausted"}}`,
				want:       AntigravityProbeStatusRateLimited,
			},
			{
				name:       "http_401_access_token_expired_remains_unauthorized",
				httpStatus: http.StatusUnauthorized,
				body:       `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
				want:       AntigravityProbeStatusUnauthorized,
			},
			{
				name:       "http_500_with_scope_text_is_not_scope_insufficient",
				httpStatus: http.StatusInternalServerError,
				body:       `{"error":{"code":500,"status":"INTERNAL","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				want:       AntigravityProbeStatusError,
			},
			{
				name:       "http_200_inband_500_with_scope_text_is_not_scope_insufficient",
				httpStatus: http.StatusOK,
				body:       `{"error":{"code":500,"status":"INTERNAL","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				want:       AntigravityProbeStatusError,
			},
			{
				name:       "http_403_typeless_detail_scope_reason_ignored_and_falls_back",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"caller lacks permission","details":[{"reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				want:       AntigravityProbeStatusBackendPermissionDenied,
			},
			{
				name:       "http_403_wire_with_inner_401_access_token_expired_is_strict_denial",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_200_inband_401_access_token_expired_remains_unauthorized",
				httpStatus: http.StatusOK,
				body:       `{"error":{"code":401,"status":"UNAUTHENTICATED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_EXPIRED"}]}}`,
				want:       AntigravityProbeStatusUnauthorized,
			},
			{
				name:       "http_500_wire_with_inner_403_scope_errorinfo_is_transient_not_forbidden",
				httpStatus: http.StatusInternalServerError,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				want:       AntigravityProbeStatusTransientError,
			},
			{
				name:       "http_400_unstructured_invalid_argument_scope_text_is_not_scope_insufficient",
				httpStatus: http.StatusBadRequest,
				body:       `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"invalid payload mentioning ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				want:       AntigravityProbeStatusError,
			},
			{
				name:       "http_200_inband_400_unstructured_scope_text_is_not_scope_insufficient",
				httpStatus: http.StatusOK,
				body:       `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"echoed ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				want:       AntigravityProbeStatusError,
			},
			{
				name:       "http_400_raw_text_scope_is_not_scope_insufficient",
				httpStatus: http.StatusBadRequest,
				body:       `plain text ACCESS_TOKEN_SCOPE_INSUFFICIENT`,
				want:       AntigravityProbeStatusError,
			},
			{
				name:       "http_403_oauth_invalid_scope_is_not_scope_insufficient",
				httpStatus: http.StatusForbidden,
				body:       `{"error":"invalid_scope"}`,
				want:       AntigravityProbeStatusForbidden,
			},
			{
				name:       "http_400_oauth_invalid_scope_is_scope_insufficient",
				httpStatus: http.StatusBadRequest,
				body:       `{"error":"invalid_scope"}`,
				want:       AntigravityProbeStatusScopeInsufficient,
			},
			{
				name:       "http_400_structured_errorinfo_scope_is_scope_insufficient",
				httpStatus: http.StatusBadRequest,
				body:       `{"error":{"code":400,"status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}]}}`,
				want:       AntigravityProbeStatusScopeInsufficient,
			},
			{
				name:       "http_403_unstructured_message_scope_is_scope_insufficient",
				httpStatus: http.StatusForbidden,
				body:       `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`,
				want:       AntigravityProbeStatusScopeInsufficient,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				client := &http.Client{
					Transport: aicodeProbeRoundTripper(func(*http.Request) (*http.Response, error) {
						return &http.Response{
							StatusCode: tc.httpStatus,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(tc.body)),
						}, nil
					}),
				}
				_, status, errCfg := FetchAICodeConfig(context.Background(), AICodeProbeRequest{AccessToken: "tok", HTTPClient: client})
				if errCfg == nil || status != tc.want {
					t.Fatalf("FetchAICodeConfig(%s) = (status=%v, err=%v), want status=%v", tc.name, status, errCfg, tc.want)
				}
			})
		}
	})
}

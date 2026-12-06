package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	agresponses "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/antigravity/openai/responses"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityAICodeWireDenialClosesCredentialGeneration(t *testing.T) {
	now := time.Unix(1800000000, 0)
	oldClock := antigravityNow
	antigravityNow = func() time.Time { return now }
	t.Cleanup(func() { antigravityNow = oldClock })
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	var mintCalls, inferenceCalls int
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case "https://oauth2.googleapis.com/token":
			mintCalls++
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"access_token":"downscoped","expires_in":7200,"scope":"https://www.googleapis.com/auth/aicode"}`))}, nil
		case "https://aicode.googleapis.com/v1alpha:generateContent":
			inferenceCalls++
			return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":403,"status":"PERMISSION_DENIED"}}`))}, nil
		default:
			t.Errorf("refusal must not produce a request to %s", req.URL)
			return nil, errors.New("unexpected route")
		}
	})
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(rt))
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity", RegistrationEpoch: 1, Metadata: map[string]any{
		"access_token": "broad", "refresh_token": "grant", "project_id": "verified-project", "paid_tier": "g1-pro-tier",
		"expired": now.Add(24 * time.Hour).Format(time.RFC3339),
	}}
	e := NewAntigravityExecutor(&config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}})
	request := cliproxyexecutor.Request{Model: "gemini-2.5-flash", Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini}
	assertRejected := func(auth *cliproxyauth.Auth) {
		t.Helper()
		_, err := e.Execute(ctx, auth, request, opts)
		if s, ok := errors.AsType[statusErr](err); !ok || s.StatusCode() != http.StatusForbidden {
			t.Fatalf("Execute = %v, want refusal", err)
		}
	}
	assertRejected(auth)
	now = now.Add(time.Hour - time.Nanosecond)
	assertRejected(auth.Clone())
	if _, err := e.PrepareRequestAuth(ctx, auth); err == nil || mintCalls != 1 || inferenceCalls != 1 {
		t.Fatalf("cached refusal allowed network: prepare=%v, mint=%d, inference=%d", err, mintCalls, inferenceCalls)
	}
	newGeneration := auth.Clone()
	newGeneration.RegistrationEpoch++
	assertRejected(newGeneration)
	if mintCalls != 2 || inferenceCalls != 2 {
		t.Fatalf("fresh generation reused refusal: mint=%d, inference=%d", mintCalls, inferenceCalls)
	}
	now = now.Add(time.Nanosecond)
	assertRejected(auth)
	if mintCalls != 2 || inferenceCalls != 3 {
		t.Fatalf("one-hour refusal did not expire on boundary: mint=%d, inference=%d", mintCalls, inferenceCalls)
	}
}

func TestAntigravityMalformedHomeGrantDoesNotPoisonScope(t *testing.T) {
	oldFetcher := antigravityHomeAICodeForceRefreshFetcher
	t.Cleanup(func() { antigravityHomeAICodeForceRefreshFetcher = oldFetcher })
	calls := 0
	antigravityHomeAICodeForceRefreshFetcher = func(context.Context, string, string, string, string) (string, int, error) {
		calls++
		if calls == 1 {
			return "", 0, antigravity.ErrInvalidAICodeToken
		}
		return "downscoped", 3600, nil
	}
	auth := &cliproxyauth.Auth{ID: t.Name(), Index: "home-index", Provider: "antigravity", Metadata: map[string]any{"access_token": "observed"}}
	auth.Metadata["paid_tier"] = "g1-pro-tier"
	e := NewAntigravityExecutor(&config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}})
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	t.Cleanup(func() { deleteAICodeCachedToken(antigravityAICodeCacheKey(auth)) })
	selection := cliproxyauth.AntigravityModelSelection{ID: "gemini-2.5-flash"}
	_, errBuild := e.buildRequestForModelDocRouted(t.Context(), auth, "broad", selection, ojson.NewDocString(`{"request":{"contents":[]}}`), false, "", "", false)
	if s, ok := errors.AsType[statusErr](errBuild); !ok || !errors.Is(s, antigravity.ErrInvalidAICodeToken) || !s.IsRequestStop() || !s.IsRequestScoped() || s.IsCredentialScoped() {
		t.Fatalf("malformed Home grant = %v, want request stop without credential rotation or fallback", errBuild)
	}
	if token, err := e.ensureAICodeAccessToken(t.Context(), auth); err != nil || token != "downscoped" || calls != 2 {
		t.Fatalf("valid grant on next attempt = (%q, %v), requests=%d", token, err, calls)
	}
}

func TestAntigravityExplicitScopeDenialStopsBeforeMinting(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", http.RoundTripper(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		t.Errorf("unexpected request to %s for denied scope", req.URL)
		return nil, errors.New("unexpected HTTP request")
	})))
	e := NewAntigravityExecutor(&config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha}})
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{
		"aicode_scope_granted": false, "refresh_token": "local-grant", "paid_tier": "g1-pro-tier",
	}}
	selection := cliproxyauth.AntigravityModelSelection{ID: "gemini-2.5-flash"}
	built, errBuild := e.buildRequestForModelDocRouted(ctx, auth, "broad", selection, ojson.NewDocString(`{"request":{"contents":[]}}`), false, "", "", false)
	if s, ok := errors.AsType[statusErr](errBuild); !ok || s.StatusCode() != http.StatusForbidden || !s.IsCredentialScoped() || s.IsRequestScoped() || s.IsRequestStop() || built.httpReq != nil {
		t.Fatalf("explicit scope denial = %v, want credential-scoped 403 without requestStop before minting or fallback", errBuild)
	}
}

func TestAntigravityUntypedDenialStopsRequestWithoutChangingCredential(t *testing.T) {
	body := []byte(`{"error":{"details":[{"reason":"UNSUPPORTED_CLIENT"}]}}`)
	failure := newAntigravityStatusErr(http.StatusForbidden, body)
	if !failure.IsRequestStop() || failure.IsCredentialScoped() {
		t.Fatalf("untyped refusal: stop=%t, credential scoped=%t", failure.IsRequestStop(), failure.IsCredentialScoped())
	}
}

func TestAntigravityProjectDenialIsNot429Quota(t *testing.T) {
	body := []byte(`{"error":{"status":"RESOURCE_EXHAUSTED","message":"per day quota","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"PROJECT_DISABLED"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}]}}`)
	if decision := decideAntigravity429(body); decision.kind != antigravity429DecisionPolicyDenied || decision.reason != "PROJECT_DISABLED" {
		t.Fatalf("429 decision = %+v, want PROJECT_DISABLED policy denial", decision)
	}
}

func TestAntigravityCompactionWirePreservesOnlyInertDeclarations(t *testing.T) {
	const model = "gemini-2.5-flash"
	source := []byte(`{"tools":[{"type":"function","name":"top"}],"tool_choice":"required","additional_tools":[{"type":"function","name":"extra"}],"input":[{"type":"additional_tools","tools":[{"type":"function","name":"inline"}]},{"type":"reasoning","encrypted_content":"private-test-reasoning"},{"type":"message","role":"user","content":"hello"}]}`)
	summary := helps.PrepareAntigravityPublicCompactionSummaryPayload(source, model)
	if strings.Contains(string(summary), "private-test-reasoning") {
		t.Fatal("private reasoning reached the public summary")
	}
	translated, errTranslate := agresponses.ConvertOpenAIResponsesRequestToAntigravity(model, summary, false)
	if errTranslate != nil {
		t.Fatal(errTranslate)
	}
	auth := &cliproxyauth.Auth{ID: t.Name(), Metadata: map[string]any{"project_id": "verified-project"}}
	for _, tc := range []struct {
		name          string
		filter        []string
		overrideAlias bool
	}{
		{name: "retain declarations"},
		{name: "respect filter", filter: []string{"tools", "toolConfig"}},
		{name: "reject alias introduced by payload rules", overrideAlias: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal}}
			if len(tc.filter) > 0 {
				cfg.Payload.Filter = []config.PayloadFilterRule{{Models: []config.PayloadModelRule{{Name: model}}, Params: tc.filter}}
			}
			if tc.overrideAlias {
				cfg.Payload.OverrideRaw = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: model}}, Params: map[string]any{"tool_config": `{"function_calling_config":{"mode":"NONE"}}`}}}
			}
			ctx := context.WithValue(t.Context(), antigravityPublicCompactionKey{}, true)
			finalizer := helps.NewPayloadFinalizer(cfg, "antigravity", model, "antigravity", "request", translated, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})
			ctx = helps.WithPayloadFinalizer(ctx, finalizer)
			e := NewAntigravityExecutor(cfg)
			built, errBuild := e.buildRequestForModelDocRouted(ctx, auth, "broad", cliproxyauth.AntigravityModelSelection{ID: model}, ojson.NewDoc(translated), false, "", "", false)
			if tc.overrideAlias {
				if s, ok := errors.AsType[statusErr](errBuild); !ok || s.StatusCode() != http.StatusBadRequest || !s.IsRequestStop() || built.httpReq != nil {
					t.Fatalf("alias override = %v, want rejection before request send", errBuild)
				}
				return
			}
			if errBuild != nil {
				t.Fatal(errBuild)
			}
			wire := ojson.ParseBytes(built.payload)
			if len(tc.filter) > 0 {
				if wire.Get("request.tools").Exists() || wire.Get("request.toolConfig").Exists() {
					t.Fatal("payload rules were overwritten")
				}
				return
			}
			if wire.Get("request.toolConfig.functionCallingConfig.mode").Str != "NONE" {
				t.Fatal("compaction tool execution was not disabled on the wire")
			}
			declarations := wire.Get("request.tools.0.functionDeclarations").Array()
			if len(declarations) != 3 {
				t.Fatalf("wire contains %d declarations, want 3", len(declarations))
			}
		})
	}
}

func TestAntigravityCompactionFinalToolValidation(t *testing.T) {
	ctx := context.WithValue(t.Context(), antigravityPublicCompactionKey{}, true)
	for _, tc := range []struct {
		name, payload string
		wantAllowed   bool
	}{
		{"inert declarations", `{"request":{"tools":[{"functionDeclarations":[{"name":"lookup"}]}],"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}}}`, true},
		{"tools filtered", `{"request":{"contents":[]}}`, true},
		{"flat snake case with ordinary parameters", `{"tools":[{"function_declarations":[{"name":"lookup","parameters":{"properties":{"tools":{"type":"string"},"tools":{"type":"integer"},"toolConfig":{},"tool_config":{}}}}]}],"tool_config":{"function_calling_config":{"mode":3},"include_server_side_tool_invocations":false}}`, true},
		{"mode filtered", `{"request":{"tools":[{"functionDeclarations":[{"name":"lookup"}]}]}}`, false},
		{"mode overridden", `{"request":{"tools":[{"functionDeclarations":[]}],"toolConfig":{"functionCallingConfig":{"mode":"ANY"}}}}`, false},
		{"native tool overridden", `{"tools":[{"googleSearch":{}}],"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}}`, false},
		{"alias tries to execute", `{"tools":[{"functionDeclarations":[]}],"toolConfig":{"functionCallingConfig":{"mode":"NONE"}},"tool_config":{"function_calling_config":{"mode":"AUTO"}}}`, false},
		{"duplicate request", `{"request":{},"\u0072equest":{"tools":[{"googleSearch":{}}]}}`, false},
		{"duplicate tools", `{"request":{"tools":[],"tools":[{"googleSearch":{}}]}}`, false},
		{"flat and wrapped tools", `{"tools":[],"request":{"tools":[]}}`, false},
		{"duplicate null tool config", `{"request":{"toolConfig":null,"toolConfig":null}}`, false},
		{"safe tool config aliases", `{"toolConfig":{},"tool_config":{}}`, false},
		{"tool choice aliases", `{"request":{"toolChoice":null,"tool_choice":null}}`, false},
		{"additional tool aliases", `{"additionalTools":null,"request":{"additional_tools":null}}`, false},
		{"declaration aliases", `{"tools":[{"functionDeclarations":[],"function_declarations":[]}],"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}}`, false},
		{"function config aliases", `{"toolConfig":{"functionCallingConfig":{"mode":"NONE"},"function_calling_config":{"mode":"NONE"}}}`, false},
		{"duplicate mode", `{"toolConfig":{"functionCallingConfig":{"mode":"NONE","mode":"ANY"}}}`, false},
		{"invocation flag aliases", `{"toolConfig":{"includeServerSideToolInvocations":false,"include_server_side_tool_invocations":false}}`, false},
		{"allowed function aliases", `{"toolConfig":{"functionCallingConfig":{"mode":"NONE","allowedFunctionNames":[],"allowed_function_names":[]}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(tc.payload)
			before := doc.String()
			if err := validateAntigravityPostFinalizeRequest(ctx, doc, nil); (err == nil) != tc.wantAllowed {
				t.Fatalf("validation = %v", err)
			}
			if doc.String() != before {
				t.Fatal("post-finalize validation mutated payload")
			}
		})
	}
	if err := validateAntigravityCompactionSummaryOutput([]byte(`{"output":[{"type":"function_call","name":"lookup"}]}`)); err == nil {
		t.Fatal("unexpected tool invocation was accepted as summary output")
	}
}

func TestAntigravityCompactionDisablesSnakeCaseToolConfig(t *testing.T) {
	t.Run("helper canonicalizes snake_case tool_config", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			payload        string
			wantToolConfig bool
		}{
			{
				name:           "tools and snake_case tool_config",
				payload:        `{"request":{"tools":[{"functionDeclarations":[{"name":"lookup"}]}],"tool_config":{"function_calling_config":{"mode":"AUTO"}}}}`,
				wantToolConfig: true,
			},
			{
				name:           "only snake_case tool_config without tools",
				payload:        `{"request":{"contents":[],"tool_config":{"function_calling_config":{"mode":"AUTO"}}}}`,
				wantToolConfig: true,
			},
			{
				name:           "both camelCase toolConfig and snake_case tool_config",
				payload:        `{"request":{"toolConfig":{"functionCallingConfig":{"mode":"ANY"}},"tool_config":{"function_calling_config":{"mode":"AUTO"}}}}`,
				wantToolConfig: true,
			},
			{
				name:           "no tools and no tool config",
				payload:        `{"request":{"contents":[]}}`,
				wantToolConfig: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				doc := ojson.NewDocString(tc.payload)
				disableAntigravityPublicCompactionToolExecutionDoc(doc)
				if doc.Get("request.tool_config").Exists() {
					t.Fatalf("request.tool_config was not removed: %s", doc.String())
				}
				if !tc.wantToolConfig {
					if doc.Get("request.toolConfig").Exists() {
						t.Fatalf("unexpected request.toolConfig added: %s", doc.String())
					}
					return
				}
				if got := doc.Get("request.toolConfig.functionCallingConfig.mode").Str; got != "NONE" {
					t.Fatalf("request.toolConfig.functionCallingConfig.mode = %q, want NONE; doc=%s", got, doc.String())
				}
			})
		}
	})

	t.Run("v1internal compaction builder deduplicates snake_case tool_config", func(t *testing.T) {
		const model = "gemini-2.5-flash"
		auth := &cliproxyauth.Auth{ID: t.Name(), Metadata: map[string]any{"project_id": "verified-project"}}
		for _, tc := range []struct {
			name           string
			payload        string
			filter         []string
			wantToolConfig bool
		}{
			{
				name:           "tools and snake_case tool_config",
				payload:        `{"request":{"contents":[{"role":"user","parts":[{"text":"summarize"}]}],"tools":[{"functionDeclarations":[{"name":"lookup"}]}],"tool_config":{"function_calling_config":{"mode":"AUTO"}}}}`,
				wantToolConfig: true,
			},
			{
				name:           "only snake_case tool_config without tools",
				payload:        `{"request":{"contents":[{"role":"user","parts":[{"text":"summarize"}]}],"tool_config":{"function_calling_config":{"mode":"AUTO"}}}}`,
				wantToolConfig: true,
			},
			{
				name:           "payload filter remains final barrier after tool_config cleanup",
				payload:        `{"request":{"contents":[{"role":"user","parts":[{"text":"summarize"}]}],"tool_config":{"function_calling_config":{"mode":"AUTO"}}}}`,
				filter:         []string{"toolConfig"},
				wantToolConfig: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := &config.Config{Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal}}
				if len(tc.filter) > 0 {
					cfg.Payload.Filter = []config.PayloadFilterRule{{Models: []config.PayloadModelRule{{Name: model}}, Params: tc.filter}}
				}
				ctx := context.WithValue(t.Context(), antigravityPublicCompactionKey{}, true)
				finalizer := helps.NewPayloadFinalizer(cfg, "antigravity", model, "antigravity", "request", []byte(tc.payload), cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})
				ctx = helps.WithPayloadFinalizer(ctx, finalizer)
				e := NewAntigravityExecutor(cfg)
				built, errBuild := e.buildRequestForModelDocRouted(ctx, auth, "broad", cliproxyauth.AntigravityModelSelection{ID: model}, ojson.NewDocString(tc.payload), false, "", "", false)
				if errBuild != nil {
					t.Fatalf("buildRequestForModelDocRouted() error = %v", errBuild)
				}
				wire := ojson.ParseBytes(built.payload)
				if wire.Get("request.tool_config").Exists() {
					t.Fatalf("wire payload retained snake_case request.tool_config: %s", built.payload)
				}
				if !tc.wantToolConfig {
					if wire.Get("request.toolConfig").Exists() {
						t.Fatalf("payload filter was not respected on wire payload: %s", built.payload)
					}
					return
				}
				if got := wire.Get("request.toolConfig.functionCallingConfig.mode").Str; got != "NONE" {
					t.Fatalf("wire request.toolConfig.functionCallingConfig.mode = %q, want NONE; payload=%s", got, built.payload)
				}
			})
		}
	})
}

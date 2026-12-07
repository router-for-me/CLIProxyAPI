package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestResolveAntigravityRequestBaseURL(t *testing.T) {
	t.Run("default uses daily endpoint", func(t *testing.T) {
		if got := resolveAntigravityRequestBaseURL(&cliproxyauth.Auth{}); got != antigravityBaseURLDaily {
			t.Fatalf("base URL = %q, want %q", got, antigravityBaseURLDaily)
		}
	})

	t.Run("custom attribute endpoint remains supported", func(t *testing.T) {
		auth := &cliproxyauth.Auth{Attributes: map[string]string{"base_url": "https://enterprise.example.com/"}}
		if got := resolveAntigravityRequestBaseURL(auth); got != "https://enterprise.example.com" {
			t.Fatalf("base URL = %q, want custom endpoint", got)
		}
	})

	t.Run("credential metadata cannot override endpoint", func(t *testing.T) {
		t.Setenv("ANTIGRAVITY_MODEL_ENDPOINT_URL", "http://127.0.0.1:12345")
		auth := &cliproxyauth.Auth{Metadata: map[string]any{"base_url": "https://enterprise.example.com/"}}
		if got := resolveAntigravityRequestBaseURL(auth); got != "http://127.0.0.1:12345" {
			t.Fatalf("base URL = %q, want administrator endpoint", got)
		}
	})
}

func TestAntigravityLoadCodeAssistBaseURL(t *testing.T) {
	for _, tc := range []struct {
		name string
		auth *cliproxyauth.Auth
		want string
	}{
		{"default daily", &cliproxyauth.Auth{}, antigravityBaseURLDaily},
		{"custom attribute", &cliproxyauth.Auth{Attributes: map[string]string{"base_url": antigravityBaseURLProd + "/"}}, antigravityBaseURLProd},
		{"untrusted metadata", &cliproxyauth.Auth{Metadata: map[string]any{"base_url": "https://enterprise.example.com/"}}, antigravityBaseURLDaily},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := antigravityLoadCodeAssistBaseURL(tc.auth); got != tc.want {
				t.Fatalf("loadCodeAssist base URL = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAntigravityBuildRequest_SanitizesGeminiToolSchema(t *testing.T) {
	body := buildRequestBodyFromPayload(t, "gemini-2.5-pro")

	decl := extractFirstFunctionDeclaration(t, body)
	if _, ok := decl["parametersJsonSchema"]; ok {
		t.Fatalf("parametersJsonSchema should be renamed to parameters")
	}

	params, ok := decl["parameters"].(map[string]any)
	if !ok {
		t.Fatalf("parameters missing or invalid type")
	}
	assertSchemaSanitizedAndPropertyPreserved(t, params)
}

func TestAntigravityBuildRequest_SanitizesAntigravityToolSchema(t *testing.T) {
	body := buildRequestBodyFromPayload(t, "claude-opus-4-6")

	decl := extractFirstFunctionDeclaration(t, body)
	params, ok := decl["parameters"].(map[string]any)
	if !ok {
		t.Fatalf("parameters missing or invalid type")
	}
	assertSchemaSanitizedAndPropertyPreserved(t, params)
}

func TestAntigravityBuildRequest_SkipsSchemaSanitizationWithoutToolsField(t *testing.T) {
	body := buildRequestBodyFromRawPayload(t, "gemini-3.1-flash-image", []byte(`{
		"request": {
			"contents": [
				{
					"role": "user",
					"x-debug": "keep-me",
					"parts": [
						{
							"text": "hello"
						}
					]
				}
			],
			"nonSchema": {
				"nullable": true,
				"x-extra": "keep-me"
			},
			"generationConfig": {
				"maxOutputTokens": 128
			}
		}
	}`))

	assertNonSchemaRequestPreserved(t, body)
}

func TestAntigravityBuildRequest_SkipsSchemaSanitizationWithEmptyToolsArray(t *testing.T) {
	body := buildRequestBodyFromRawPayload(t, "gemini-3.1-flash-image", []byte(`{
		"request": {
			"tools": [],
			"contents": [
				{
					"role": "user",
					"x-debug": "keep-me",
					"parts": [
						{
							"text": "hello"
						}
					]
				}
			],
			"nonSchema": {
				"nullable": true,
				"x-extra": "keep-me"
			},
			"generationConfig": {
				"maxOutputTokens": 128
			}
		}
	}`))

	assertNonSchemaRequestPreserved(t, body)
}

func TestAntigravityBuildRequest_UsesAuthProjectID(t *testing.T) {
	body := buildRequestBodyFromRawPayload(t, "gemini-3.1-pro", []byte(`{
		"request": {
			"contents": [
				{
					"role": "user",
					"parts": [{"text": "hello"}]
				}
			]
		}
	}`))

	if got, ok := body["project"].(string); !ok || got != "project-1" {
		t.Fatalf("project should come from auth metadata, got=%v", body["project"])
	}
}

func TestAntigravityBuildRequest_UsesRouteModelWhenPayloadContainsDifferentModel(t *testing.T) {
	body := buildRequestBodyFromRawPayload(t, "gemini-3-flash-agent", []byte(`{
		"model": "gemini-3.1-flash-lite",
		"request": {
			"contents": [
				{
					"role": "user",
					"parts": [{"text": "Perform a web search"}]
				}
			],
			"tools": [{"googleSearch": {}}]
		}
	}`))

	if got, ok := body["model"].(string); !ok || got != "gemini-3-flash-agent" {
		t.Fatalf("request model should stay on route model, got=%v", body["model"])
	}
}

func TestAntigravityBuildRequestUsesDerivedSessionIDAndPreservesExplicit(t *testing.T) {
	t.Parallel()

	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "project-1"}}
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
	req, err := executor.buildRequest(context.Background(), auth, "token", "gemini-3.1-pro", payload, false, "", "https://example.com", "-123456789")
	if err != nil {
		t.Fatalf("buildRequest error: %v", err)
	}
	body := requestBody(t, req)
	request, ok := body["request"].(map[string]any)
	if !ok {
		t.Fatalf("request missing or invalid: %v", body["request"])
	}
	if got := request["sessionId"]; got != "-123456789" {
		t.Fatalf("request.sessionId = %v, want -123456789", got)
	}

	explicitPayload := []byte(`{"request":{"sessionId":"-987654321","contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
	explicitReq, errExplicit := executor.buildRequest(context.Background(), auth, "token", "gemini-3.1-pro", explicitPayload, false, "", "https://example.com", "-123456789")
	if errExplicit != nil {
		t.Fatalf("buildRequest explicit error: %v", errExplicit)
	}
	explicitBody := requestBody(t, explicitReq)
	explicitRequest, ok := explicitBody["request"].(map[string]any)
	if !ok {
		t.Fatalf("explicit request missing or invalid: %v", explicitBody["request"])
	}
	if got := explicitRequest["sessionId"]; got != "-987654321" {
		t.Fatalf("explicit request.sessionId = %v, want -987654321", got)
	}
}

func TestAntigravityBuildRequest_PreservesIndependentWebSearchRequestType(t *testing.T) {
	body := buildRequestBodyFromRawPayload(t, "gemini-3.1-flash-lite", []byte(`{
		"requestType": "web_search",
		"request": {
			"contents": [
				{
					"role": "user",
					"parts": [{"text": "北京天气 2026-06-12"}]
				}
			],
			"tools": [
				{
					"googleSearch": {
						"enhancedContent": {
							"imageSearch": {
								"maxResultCount": 5
							}
						}
					}
				}
			],
			"generationConfig": {
				"candidateCount": 1
			}
		}
	}`))

	if got, ok := body["requestType"].(string); !ok || got != "web_search" {
		t.Fatalf("requestType should stay web_search, got=%v", body["requestType"])
	}
	if _, ok := body["requestId"]; ok {
		t.Fatalf("web_search request should not add requestId: %v", body["requestId"])
	}
	request, ok := body["request"].(map[string]any)
	if !ok {
		t.Fatalf("request missing or invalid: %v", body["request"])
	}
	if _, ok := request["sessionId"]; ok {
		t.Fatalf("web_search request should not add request.sessionId: %v", request["sessionId"])
	}
	if got, ok := body["project"].(string); !ok || got != "project-1" {
		t.Fatalf("project should come from auth metadata, got=%v", body["project"])
	}
}

func TestShouldResolveAntigravityWebSearchGroundingURLsRequiresTypedWebSearchAndSearchRequest(t *testing.T) {
	original := []byte(`{"tools":[{"type":"web_search_20250305","name":"web_search"}]}`)
	originalResponses := []byte(`{"tools":[{"type":"web_search"}]}`)
	originalResponsesPreview := []byte(`{"tools":[{"type":"web_search_preview_2025_03_11"}]}`)
	translatedWithGoogleSearch := []byte(`{"requestType":"web_search","request":{"tools":[{"googleSearch":{}}]}}`)
	translatedWithoutGoogleSearch := []byte(`{"request":{"contents":[]}}`)

	if !shouldResolveAntigravityWebSearchGroundingURLs(sdktranslator.FormatClaude, original, translatedWithGoogleSearch) {
		t.Fatal("expected typed Claude web search translated to web_search request to resolve grounding URLs")
	}
	if !shouldResolveAntigravityWebSearchGroundingURLs(sdktranslator.FormatOpenAIResponse, originalResponses, translatedWithGoogleSearch) {
		t.Fatal("expected typed OpenAI Responses web search translated to web_search request to resolve grounding URLs")
	}
	if !shouldResolveAntigravityWebSearchGroundingURLs(sdktranslator.FormatOpenAIResponse, originalResponsesPreview, translatedWithGoogleSearch) {
		t.Fatal("expected web_search_preview_2025_03_11 translated to web_search request to resolve grounding URLs")
	}
	if shouldResolveAntigravityWebSearchGroundingURLs(sdktranslator.FormatClaude, original, translatedWithoutGoogleSearch) {
		t.Fatal("expected request without googleSearch to skip grounding URL resolution")
	}
	if shouldResolveAntigravityWebSearchGroundingURLs(sdktranslator.FormatOpenAI, original, translatedWithGoogleSearch) {
		t.Fatal("expected non-Claude/non-Responses source format to skip grounding URL resolution")
	}
}

func TestAntigravityPrepareRequestAuth_FetchesMissingProjectID(t *testing.T) {
	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{
		"access_token": "token",
		"expired":      time.Now().Add(1 * time.Hour).Format(time.RFC3339),
	}}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist" {
			t.Fatalf("unexpected project discovery request: %s", req.URL.String())
		}
		if got := req.Header.Get("X-Goog-Api-Client"); got != "" {
			t.Fatalf("X-Goog-Api-Client = %q, want empty", got)
		}
		raw, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			t.Fatalf("read discovery body: %v", errRead)
		}
		if !strings.Contains(string(raw), `"ideType":"ANTIGRAVITY"`) {
			t.Fatalf("unexpected discovery body: %s", string(raw))
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"fetched-project"}`)),
		}, nil
	}))

	updated, err := executor.PrepareRequestAuth(ctx, auth)
	if err != nil {
		t.Fatalf("PrepareRequestAuth error: %v", err)
	}
	if updated == nil {
		t.Fatalf("PrepareRequestAuth returned nil auth")
	}
	if _, ok := auth.Metadata["project_id"]; ok {
		t.Fatalf("original auth metadata should not be mutated")
	}
	if got, ok := updated.Metadata["project_id"].(string); !ok || got != "fetched-project" {
		t.Fatalf("updated auth metadata project_id = %v, want fetched-project", updated.Metadata["project_id"])
	}
}

func TestAntigravityPrepareRequestAuth_UpstreamForbiddenPreserves403(t *testing.T) {
	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{
		"access_token": "token",
		"expired":      time.Now().Add(1 * time.Hour).Format(time.RFC3339),
	}}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":403,"message":"The caller does not have permission"}}`)),
		}, nil
	}))

	_, err := executor.PrepareRequestAuth(ctx, auth)
	if err == nil {
		t.Fatalf("PrepareRequestAuth should fail on upstream 403")
	}
	status, ok := err.(interface{ StatusCode() int })
	if !ok {
		t.Fatalf("error should expose StatusCode(), got %T (%v)", err, err)
	}
	if got := status.StatusCode(); got != http.StatusForbidden {
		t.Fatalf("status code = %d, want %d", got, http.StatusForbidden)
	}
}

func TestAntigravityBuildRequest_RejectsMissingProjectID(t *testing.T) {
	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{}}

	_, err := executor.buildRequest(context.Background(), auth, "token", "gemini-3.1-pro", []byte(`{"request":{}}`), false, "", "https://example.com")
	if err == nil {
		t.Fatalf("buildRequest should fail when auth has no project_id")
	}
	status, ok := err.(interface{ StatusCode() int })
	if !ok {
		t.Fatalf("error should expose status code, got %T", err)
	}
	if got := status.StatusCode(); got != http.StatusServiceUnavailable {
		t.Fatalf("status code = %d, want %d", got, http.StatusServiceUnavailable)
	}
	scoped, okScoped := err.(interface{ IsCredentialScoped() bool })
	if !okScoped || !scoped.IsCredentialScoped() {
		t.Fatalf("missing project_id error should be credential-scoped, got %T (%v)", err, err)
	}
}

func TestAntigravityExecutor_Claude55ExplicitThinkingLevelPreserved(t *testing.T) {
	sseResponse := "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"OK\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":1,\"candidatesTokenCount\":1,\"totalTokenCount\":2}}}\n\n"
	for _, model := range []string{"claude-sonnet-5-5-high", "claude-opus-5-5-high"} {
		for _, tc := range []struct {
			level string
			want  string
		}{
			{level: "low", want: "LOW"},
			{level: "medium", want: "MEDIUM"},
			{level: "high", want: "HIGH"},
		} {
			level := tc.level
			for _, stream := range []bool{false, true} {
				modeName := "non_stream"
				if stream {
					modeName = "stream"
				}
				t.Run(model+"/"+level+"/"+modeName, func(t *testing.T) {
					var capturedBody []byte
					ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						raw, errRead := io.ReadAll(req.Body)
						if errRead != nil {
							return nil, errRead
						}
						if errClose := req.Body.Close(); errClose != nil {
							return nil, errClose
						}
						capturedBody = raw
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": {"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader(sseResponse)),
							Request:    req,
						}, nil
					}))

					executor := NewAntigravityExecutor(&config.Config{})
					auth := &cliproxyauth.Auth{
						ID:       "ag-claude-55-test",
						Provider: "antigravity",
						Metadata: map[string]any{
							"access_token": "token",
							"project_id":   "project-1",
							"expired":      time.Now().Add(time.Hour).Format(time.RFC3339),
						},
					}
					payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"Reply OK"}]}],"generationConfig":{"maxOutputTokens":128000,"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"` + level + `"}}}`)
					req := cliproxyexecutor.Request{Model: model, Payload: payload}
					opts := cliproxyexecutor.Options{
						SourceFormat:    sdktranslator.FormatGemini,
						ResponseFormat:  sdktranslator.FormatGemini,
						OriginalRequest: payload,
						Stream:          stream,
					}

					if stream {
						res, errStream := executor.ExecuteStream(ctx, auth, req, opts)
						if errStream != nil {
							t.Fatalf("ExecuteStream() error = %v", errStream)
						}
						for chunk := range res.Chunks {
							if chunk.Err != nil {
								t.Fatalf("stream chunk error = %v", chunk.Err)
							}
						}
					} else {
						if _, errExec := executor.Execute(ctx, auth, req, opts); errExec != nil {
							t.Fatalf("Execute() error = %v", errExec)
						}
					}

					if got := ojson.GetBytes(capturedBody, "request.generationConfig.thinkingConfig.thinkingLevel").String(); got != tc.want {
						t.Fatalf("thinkingLevel = %q, want %q; body=%s", got, tc.want, capturedBody)
					}
					if budget := ojson.GetBytes(capturedBody, "request.generationConfig.thinkingConfig.thinkingBudget"); budget.Exists() {
						t.Fatalf("thinkingBudget should be absent, got %s; body=%s", budget.Raw, capturedBody)
					}
					if include := ojson.GetBytes(capturedBody, "request.generationConfig.thinkingConfig.includeThoughts"); !include.Exists() || !include.Bool() {
						t.Fatalf("includeThoughts = %s, want true; body=%s", include.Raw, capturedBody)
					}
				})
			}
		}
	}
}

func TestAntigravityExecutor_Gemini4EmitsUppercaseThinkingLevelAndRespectsPayloadOverride(t *testing.T) {
	nonStreamResponse := `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}}`
	sseResponse := "data: " + nonStreamResponse + "\n\n"

	cases := []struct {
		name     string
		model    string
		level    string
		stream   bool
		override string
		want     string
	}{
		{name: "neon_xhigh_non_stream", model: "gemini-4-neon-xhigh", level: "xhigh", stream: false, want: "XHIGH"},
		{name: "neon_xhigh_stream", model: "gemini-4-neon-xhigh", level: "xhigh", stream: true, want: "XHIGH"},
		{name: "argon_high_non_stream", model: "gemini-4-argon-high", level: "high", stream: false, want: "HIGH"},
		{name: "argon_high_stream", model: "gemini-4-argon-high", level: "high", stream: true, want: "HIGH"},
		{name: "payload_override_wins_over_uppercase", model: "gemini-4-neon-xhigh", level: "xhigh", stream: false, override: "medium", want: "medium"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var capturedBody []byte
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				raw, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					return nil, errRead
				}
				if errClose := req.Body.Close(); errClose != nil {
					return nil, errClose
				}
				capturedBody = raw
				contentType := "application/json"
				bodyText := nonStreamResponse
				if tc.stream {
					contentType = "text/event-stream"
					bodyText = sseResponse
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {contentType}},
					Body:       io.NopCloser(strings.NewReader(bodyText)),
					Request:    req,
				}, nil
			}))

			cfg := &config.Config{}
			if tc.override != "" {
				cfg.Payload.Override = []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "*"}},
					Params: map[string]any{"generationConfig.thinkingConfig.thinkingLevel": tc.override},
				}}
			}
			executor := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{
				ID:       "ag-gemini4-thinking-level-test",
				Provider: "antigravity",
				Metadata: map[string]any{
					"access_token": "token",
					"project_id":   "project-1",
					"expired":      time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}
			payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"Reply OK"}]}],"generationConfig":{"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"` + tc.level + `"}}}`)
			req := cliproxyexecutor.Request{Model: tc.model, Payload: payload}
			opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatGemini,
				ResponseFormat:  sdktranslator.FormatGemini,
				OriginalRequest: payload,
				Stream:          tc.stream,
			}

			if tc.stream {
				res, errStream := executor.ExecuteStream(ctx, auth, req, opts)
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v", errStream)
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error = %v", chunk.Err)
					}
				}
			} else {
				if _, errExec := executor.Execute(ctx, auth, req, opts); errExec != nil {
					t.Fatalf("Execute() error = %v", errExec)
				}
			}

			if got := ojson.GetBytes(capturedBody, "request.generationConfig.thinkingConfig.thinkingLevel").String(); got != tc.want {
				t.Fatalf("thinkingLevel = %q, want %q; body=%s", got, tc.want, capturedBody)
			}
			if budget := ojson.GetBytes(capturedBody, "request.generationConfig.thinkingConfig.thinkingBudget"); budget.Exists() {
				t.Fatalf("thinkingBudget should be absent, got %s; body=%s", budget.Raw, capturedBody)
			}
		})
	}
}

func assertNonSchemaRequestPreserved(t *testing.T, body map[string]any) {
	t.Helper()

	request, ok := body["request"].(map[string]any)
	if !ok {
		t.Fatalf("request missing or invalid type")
	}

	contents, ok := request["contents"].([]any)
	if !ok || len(contents) == 0 {
		t.Fatalf("contents missing or empty")
	}
	content, ok := contents[0].(map[string]any)
	if !ok {
		t.Fatalf("content missing or invalid type")
	}
	if got, ok := content["x-debug"].(string); !ok || got != "keep-me" {
		t.Fatalf("x-debug should be preserved when no tool schema exists, got=%v", content["x-debug"])
	}

	nonSchema, ok := request["nonSchema"].(map[string]any)
	if !ok {
		t.Fatalf("nonSchema missing or invalid type")
	}
	if _, ok := nonSchema["nullable"]; !ok {
		t.Fatalf("nullable should be preserved outside schema cleanup path")
	}
	if got, ok := nonSchema["x-extra"].(string); !ok || got != "keep-me" {
		t.Fatalf("x-extra should be preserved outside schema cleanup path, got=%v", nonSchema["x-extra"])
	}

	if generationConfig, ok := request["generationConfig"].(map[string]any); ok {
		if _, ok := generationConfig["maxOutputTokens"]; ok {
			t.Fatalf("maxOutputTokens should still be removed for non-Claude requests")
		}
	}
}

func buildRequestBodyFromPayload(t *testing.T, modelName string) map[string]any {
	t.Helper()
	return buildRequestBodyFromRawPayload(t, modelName, []byte(`{
		"request": {
			"tools": [
				{
					"function_declarations": [
						{
							"name": "tool_1",
							"parametersJsonSchema": {
								"$schema": "http://json-schema.org/draft-07/schema#",
								"$id": "root-schema",
								"$comment": "root comment should be removed",
								"type": "object",
								"properties": {
									"$id": {"type": "string"},
									"arg": {
										"type": "object",
										"$comment": "nested comment should be removed",
										"prefill": "hello",
										"properties": {
											"mode": {
												"type": "string",
												"deprecated": true,
												"enum": ["a", "b"],
												"enumDescriptions": ["Alpha", "Beta"],
												"enumTitles": ["A", "B"]
											}
										}
									}
								},
								"patternProperties": {
									"^x-": {"type": "string"}
								}
							}
						}
					]
				}
			]
		}
	}`))
}

func buildRequestBodyFromRawPayload(t *testing.T, modelName string, payload []byte) map[string]any {
	t.Helper()

	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "project-1"}}

	req, err := executor.buildRequest(context.Background(), auth, "token", modelName, payload, false, "", "https://example.com")
	if err != nil {
		t.Fatalf("buildRequest error: %v", err)
	}

	return requestBody(t, req)
}

func requestBody(t *testing.T, req *http.Request) map[string]any {
	t.Helper()

	raw, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read request body error: %v", err)
	}

	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal request body error: %v, body=%s", err, string(raw))
	}
	return body
}

func extractFirstFunctionDeclaration(t *testing.T, body map[string]any) map[string]any {
	t.Helper()

	request, ok := body["request"].(map[string]any)
	if !ok {
		t.Fatalf("request missing or invalid type")
	}
	tools, ok := request["tools"].([]any)
	if !ok || len(tools) == 0 {
		t.Fatalf("tools missing or empty")
	}
	tool, ok := tools[0].(map[string]any)
	if !ok {
		t.Fatalf("first tool invalid type")
	}
	decls, ok := tool["function_declarations"].([]any)
	if !ok || len(decls) == 0 {
		t.Fatalf("function_declarations missing or empty")
	}
	decl, ok := decls[0].(map[string]any)
	if !ok {
		t.Fatalf("first function declaration invalid type")
	}
	return decl
}

func assertSchemaSanitizedAndPropertyPreserved(t *testing.T, params map[string]any) {
	t.Helper()

	if _, ok := params["$id"]; ok {
		t.Fatalf("root $id should be removed from schema")
	}
	if _, ok := params["$comment"]; ok {
		t.Fatalf("root $comment should be removed from schema")
	}
	if _, ok := params["patternProperties"]; ok {
		t.Fatalf("patternProperties should be removed from schema")
	}

	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties missing or invalid type")
	}
	if _, ok := props["$id"]; !ok {
		t.Fatalf("property named $id should be preserved")
	}

	arg, ok := props["arg"].(map[string]any)
	if !ok {
		t.Fatalf("arg property missing or invalid type")
	}
	if _, ok := arg["prefill"]; ok {
		t.Fatalf("prefill should be removed from nested schema")
	}
	if _, ok := arg["$comment"]; ok {
		t.Fatalf("nested $comment should be removed from schema")
	}

	argProps, ok := arg["properties"].(map[string]any)
	if !ok {
		t.Fatalf("arg.properties missing or invalid type")
	}
	mode, ok := argProps["mode"].(map[string]any)
	if !ok {
		t.Fatalf("mode property missing or invalid type")
	}
	if _, ok := mode["enumTitles"]; ok {
		t.Fatalf("enumTitles should be removed from nested schema")
	}
	if _, ok := mode["enumDescriptions"]; ok {
		t.Fatalf("enumDescriptions should be removed from nested schema")
	}
	if _, ok := mode["deprecated"]; ok {
		t.Fatalf("deprecated should be removed from nested schema")
	}
}

func assertSignedInt64RequestSessionID(t *testing.T, sessionID string) int64 {
	t.Helper()
	parsed, errParse := strconv.ParseInt(sessionID, 10, 64)
	if errParse != nil || strconv.FormatInt(parsed, 10) != sessionID {
		t.Fatalf("request.sessionId = %q, want canonical signed int64 decimal (err=%v)", sessionID, errParse)
	}
	return parsed
}

func TestAntigravityExecutorSynthesizedSessionIDScopedPerCredential(t *testing.T) {
	t.Parallel()

	executor := NewAntigravityExecutor(&config.Config{})

	captureSessionID := func(t *testing.T, authID, kind, model, userText string, metadata map[string]any) string {
		t.Helper()
		var capturedBody []byte
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			var errRead error
			capturedBody, errRead = io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":400,"message":"captured"}}`)),
			}, nil
		}))
		auth := &cliproxyauth.Auth{
			ID: authID,
			Metadata: map[string]any{
				"access_token": "token",
				"expired":      time.Now().Add(2 * time.Hour).Format(time.RFC3339),
				"project_id":   "project-1",
			},
		}
		req := cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"` + userText + `"}]}]}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
			Metadata:       metadata,
		}
		switch kind {
		case "execute":
			_, _ = executor.Execute(ctx, auth, req, opts)
		case "stream":
			_, _ = executor.ExecuteStream(ctx, auth, req, opts)
		default:
			t.Fatalf("unknown route kind %q", kind)
		}
		if len(capturedBody) == 0 {
			t.Fatalf("expected upstream request body to be captured for auth=%s kind=%s model=%s", authID, kind, model)
		}
		sessionID := ojson.GetBytes(capturedBody, "request.sessionId").String()
		assertSignedInt64RequestSessionID(t, sessionID)
		return sessionID
	}

	t.Run("canonical session stays stable across models and turns on same credential and rotates on failover", func(t *testing.T) {
		meta := map[string]any{
			cliproxyexecutor.CanonicalSessionIDMetadataKey: "claude:sess-7706",
		}
		authAGemini := captureSessionID(t, "auth-a", "execute", "gemini-3.6-flash-high", "first turn text", meta)
		authAClaude := captureSessionID(t, "auth-a", "execute", "claude-sonnet-4-6", "different compacted turn text", meta)
		authAStream := captureSessionID(t, "auth-a", "stream", "gemini-3.7-flash-high", "stream turn text", meta)
		if authAGemini != authAClaude || authAGemini != authAStream {
			t.Fatalf("same credential + canonical session produced unstable request.sessionId: gemini=%q claude=%q stream=%q", authAGemini, authAClaude, authAStream)
		}

		authBGemini := captureSessionID(t, "auth-b", "execute", "gemini-3.6-flash-high", "first turn text", meta)
		authBClaude := captureSessionID(t, "auth-b", "execute", "claude-sonnet-4-6", "first turn text", meta)
		authBStream := captureSessionID(t, "auth-b", "stream", "gemini-3.6-flash-high", "first turn text", meta)
		if authBGemini == authAGemini {
			t.Fatalf("failover credential auth-b reused auth-a request.sessionId %q", authBGemini)
		}
		if authBGemini != authBClaude || authBGemini != authBStream {
			t.Fatalf("failover credential auth-b produced unstable request.sessionId across paths: gemini=%q claude=%q stream=%q", authBGemini, authBClaude, authBStream)
		}
	})

	t.Run("derived session rotates across credential failover", func(t *testing.T) {
		meta := map[string]any{
			cliproxyexecutor.DerivedSessionIDMetadataKey: "ctx:v1:derived-7706",
		}
		authAFirst := captureSessionID(t, "auth-a", "execute", "gemini-3.6-flash-high", "prompt", meta)
		authASecond := captureSessionID(t, "auth-a", "stream", "claude-sonnet-4-6", "different prompt", meta)
		if authAFirst != authASecond {
			t.Fatalf("same credential + derived session changed: first=%q second=%q", authAFirst, authASecond)
		}
		authB := captureSessionID(t, "auth-b", "execute", "gemini-3.6-flash-high", "prompt", meta)
		if authB == authAFirst {
			t.Fatalf("failover credential auth-b reused auth-a derived request.sessionId %q", authB)
		}
	})

	t.Run("content fallback rotates across credential failover", func(t *testing.T) {
		authAFirst := captureSessionID(t, "auth-a", "execute", "gemini-3.6-flash-high", "shared first prompt", nil)
		authASecond := captureSessionID(t, "auth-a", "stream", "gemini-3.7-flash-high", "shared first prompt", nil)
		if authAFirst != authASecond {
			t.Fatalf("same credential + content fallback changed: first=%q second=%q", authAFirst, authASecond)
		}
		authB := captureSessionID(t, "auth-b", "execute", "gemini-3.6-flash-high", "shared first prompt", nil)
		if authB == authAFirst {
			t.Fatalf("failover credential auth-b reused auth-a content-fallback request.sessionId %q", authB)
		}
	})
}

func TestAntigravityExecutorIncomingSessionIDScopedPerCredentialAndSubagent(t *testing.T) {
	t.Parallel()

	executor := NewAntigravityExecutor(&config.Config{})

	captureSessionID := func(t *testing.T, authID, kind, model string, sourceFormat sdktranslator.Format, payload []byte, enrich bool, metadata map[string]any) string {
		t.Helper()
		var capturedBody []byte
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			var errRead error
			capturedBody, errRead = io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":400,"message":"captured"}}`)),
			}, nil
		}))
		auth := &cliproxyauth.Auth{
			ID: authID,
			Metadata: map[string]any{
				"access_token": "token",
				"expired":      time.Now().Add(2 * time.Hour).Format(time.RFC3339),
				"project_id":   "project-1",
			},
		}
		req := cliproxyexecutor.Request{
			Model:   model,
			Payload: payload,
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   sourceFormat,
			ResponseFormat: sourceFormat,
			Metadata:       metadata,
		}
		if enrich {
			req, opts = cliproxysession.Enrich(req, opts)
		}
		switch kind {
		case "execute":
			_, _ = executor.Execute(ctx, auth, req, opts)
		case "stream":
			_, _ = executor.ExecuteStream(ctx, auth, req, opts)
		default:
			t.Fatalf("unknown route kind %q", kind)
		}
		if len(capturedBody) == 0 {
			t.Fatalf("expected upstream request body to be captured for auth=%s kind=%s model=%s", authID, kind, model)
		}
		sessionID := ojson.GetBytes(capturedBody, "request.sessionId").String()
		assertSignedInt64RequestSessionID(t, sessionID)
		return sessionID
	}

	const rawSessionID = "-987654321"
	parentGeminiPayload := []byte(`{"sessionId":"-987654321","contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	workerGeminiPayload := []byte(`{"sessionId":"-987654321","metadata":{"agent_id":"swarm-worker-1"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	nestedAntigravityPayload := []byte(`{"request":{"sessionId":"-987654321","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	nestedWorkerPayload := []byte(`{"request":{"sessionId":"-987654321","metadata":{"agent_id":"swarm-worker-1"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)

	t.Run("gemini incoming sessionId scopes per credential and isolates subagents", func(t *testing.T) {
		authAGemini := captureSessionID(t, "auth-a", "execute", "gemini-3.6-flash-high", sdktranslator.FormatGemini, parentGeminiPayload, true, nil)
		authAClaude := captureSessionID(t, "auth-a", "execute", "claude-sonnet-4-6", sdktranslator.FormatGemini, parentGeminiPayload, true, nil)
		authAStream := captureSessionID(t, "auth-a", "stream", "gemini-3.7-flash-high", sdktranslator.FormatGemini, parentGeminiPayload, true, nil)
		if authAGemini == rawSessionID {
			t.Fatalf("auth-a emitted raw incoming request.sessionId %q without credential scoping", authAGemini)
		}
		if authAGemini != authAClaude || authAGemini != authAStream {
			t.Fatalf("same credential + incoming sessionId unstable across paths: gemini=%q claude=%q stream=%q", authAGemini, authAClaude, authAStream)
		}

		authBFailover := captureSessionID(t, "auth-b", "execute", "gemini-3.6-flash-high", sdktranslator.FormatGemini, parentGeminiPayload, true, nil)
		authBFailoverStream := captureSessionID(t, "auth-b", "stream", "gemini-3.6-flash-high", sdktranslator.FormatGemini, parentGeminiPayload, true, nil)
		if authBFailover == rawSessionID || authBFailover == authAGemini {
			t.Fatalf("failover credential auth-b leaked parent sessionId: got=%q authA=%q raw=%q", authBFailover, authAGemini, rawSessionID)
		}
		if authBFailover != authBFailoverStream {
			t.Fatalf("failover credential auth-b unstable across execute/stream: exec=%q stream=%q", authBFailover, authBFailoverStream)
		}

		workerOnB := captureSessionID(t, "auth-b", "execute", "gemini-3.6-flash-high", sdktranslator.FormatGemini, workerGeminiPayload, true, nil)
		workerOnBStream := captureSessionID(t, "auth-b", "stream", "claude-sonnet-4-6", sdktranslator.FormatGemini, workerGeminiPayload, true, nil)
		if workerOnB == rawSessionID || workerOnB == authAGemini || workerOnB == authBFailover {
			t.Fatalf("subagent on auth-b leaked parent sessionId: worker=%q authA=%q authB=%q raw=%q", workerOnB, authAGemini, authBFailover, rawSessionID)
		}
		if workerOnB != workerOnBStream {
			t.Fatalf("subagent on auth-b unstable across execute/stream: exec=%q stream=%q", workerOnB, workerOnBStream)
		}

		workerOnA := captureSessionID(t, "auth-a", "execute", "gemini-3.6-flash-high", sdktranslator.FormatGemini, workerGeminiPayload, true, nil)
		if workerOnA == rawSessionID || workerOnA == authAGemini || workerOnA == workerOnB {
			t.Fatalf("subagent on auth-a collided with parent or auth-b worker: workerOnA=%q authA=%q workerOnB=%q", workerOnA, authAGemini, workerOnB)
		}
	})

	t.Run("native antigravity incoming request.sessionId scopes per credential and subagent", func(t *testing.T) {
		authA := captureSessionID(t, "auth-a", "execute", "gemini-3.6-flash-high", sdktranslator.FormatAntigravity, nestedAntigravityPayload, true, nil)
		authB := captureSessionID(t, "auth-b", "execute", "gemini-3.6-flash-high", sdktranslator.FormatAntigravity, nestedAntigravityPayload, true, nil)
		workerB := captureSessionID(t, "auth-b", "stream", "gemini-3.6-flash-high", sdktranslator.FormatAntigravity, nestedWorkerPayload, true, nil)
		if authA == rawSessionID || authB == rawSessionID || workerB == rawSessionID {
			t.Fatalf("native antigravity emitted raw incoming sessionId: authA=%q authB=%q workerB=%q", authA, authB, workerB)
		}
		if authA == authB || workerB == authA || workerB == authB {
			t.Fatalf("native antigravity failed to isolate credentials/subagent: authA=%q authB=%q workerB=%q", authA, authB, workerB)
		}
	})

	t.Run("unenriched direct call with auth ID still scopes incoming sessionId per credential", func(t *testing.T) {
		authAFirst := captureSessionID(t, "auth-a", "execute", "gemini-3.6-flash-high", sdktranslator.FormatGemini, parentGeminiPayload, false, nil)
		authASecond := captureSessionID(t, "auth-a", "stream", "claude-sonnet-4-6", sdktranslator.FormatGemini, parentGeminiPayload, false, nil)
		if authAFirst == rawSessionID {
			t.Fatalf("unenriched auth-a emitted raw incoming sessionId %q", authAFirst)
		}
		if authAFirst != authASecond {
			t.Fatalf("unenriched auth-a unstable across paths: first=%q second=%q", authAFirst, authASecond)
		}
		authB := captureSessionID(t, "auth-b", "execute", "gemini-3.6-flash-high", sdktranslator.FormatGemini, parentGeminiPayload, false, nil)
		if authB == rawSessionID || authB == authAFirst {
			t.Fatalf("unenriched failover credential auth-b leaked auth-a sessionId: authA=%q authB=%q", authAFirst, authB)
		}
	})

	t.Run("anonymous auth ID preserves explicit request.sessionId verbatim", func(t *testing.T) {
		got := captureSessionID(t, "", "execute", "gemini-3.6-flash-high", sdktranslator.FormatGemini, parentGeminiPayload, true, nil)
		if got != rawSessionID {
			t.Fatalf("anonymous auth ID request.sessionId = %q, want verbatim %q", got, rawSessionID)
		}
	})

	t.Run("image model scopes incoming sessionId per credential and subagent without synthesizing when absent", func(t *testing.T) {
		authA := captureSessionID(t, "auth-a", "execute", "gemini-3.1-flash-image", sdktranslator.FormatGemini, parentGeminiPayload, true, nil)
		authB := captureSessionID(t, "auth-b", "execute", "gemini-3.1-flash-image", sdktranslator.FormatGemini, parentGeminiPayload, true, nil)
		workerB := captureSessionID(t, "auth-b", "stream", "gemini-3.1-flash-image", sdktranslator.FormatGemini, workerGeminiPayload, true, nil)
		if authA == rawSessionID || authB == rawSessionID || workerB == rawSessionID {
			t.Fatalf("image model emitted raw incoming sessionId: authA=%q authB=%q workerB=%q", authA, authB, workerB)
		}
		if authA == authB || workerB == authA || workerB == authB {
			t.Fatalf("image model failed to isolate credentials/subagent: authA=%q authB=%q workerB=%q", authA, authB, workerB)
		}

		authAUnenriched := captureSessionID(t, "auth-a", "execute", "gemini-3.1-flash-image", sdktranslator.FormatGemini, parentGeminiPayload, false, nil)
		authBUnenriched := captureSessionID(t, "auth-b", "execute", "gemini-3.1-flash-image", sdktranslator.FormatGemini, parentGeminiPayload, false, nil)
		if authAUnenriched == rawSessionID || authBUnenriched == rawSessionID || authAUnenriched == authBUnenriched {
			t.Fatalf("unenriched image model leaked incoming sessionId: authA=%q authB=%q", authAUnenriched, authBUnenriched)
		}

		authNoSession := &cliproxyauth.Auth{ID: "auth-a", Metadata: map[string]any{"project_id": "project-1"}}
		docNoSession := ojson.NewDoc([]byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"draw"}]}]}}`))
		_, finalNoSession, errNoSession := executor.buildRequestDoc(context.Background(), authNoSession, "token", "gemini-3.1-flash-image", docNoSession, false, "", "https://example.com", "-123456789")
		if errNoSession != nil {
			t.Fatalf("buildRequestDoc image without incoming sessionId error: %v", errNoSession)
		}
		if ojson.GetBytes(finalNoSession, "request.sessionId").Exists() {
			t.Fatalf("image model without incoming sessionId should not synthesize request.sessionId: %s", string(finalNoSession))
		}
	})

	t.Run("web_search request scopes incoming sessionId per credential and subagent without synthesizing when absent", func(t *testing.T) {
		webSearchParent := []byte(`{"requestType":"web_search","request":{"sessionId":"-987654321","contents":[{"role":"user","parts":[{"text":"weather"}]}],"tools":[{"googleSearch":{}}]}}`)
		webSearchWorker := []byte(`{"requestType":"web_search","request":{"sessionId":"-987654321","metadata":{"agent_id":"swarm-worker-1"},"contents":[{"role":"user","parts":[{"text":"weather"}]}],"tools":[{"googleSearch":{}}]}}`)

		authA := captureSessionID(t, "auth-a", "execute", "gemini-3.1-flash-lite", sdktranslator.FormatAntigravity, webSearchParent, true, nil)
		authB := captureSessionID(t, "auth-b", "execute", "gemini-3.1-flash-lite", sdktranslator.FormatAntigravity, webSearchParent, true, nil)
		workerB := captureSessionID(t, "auth-b", "stream", "gemini-3.1-flash-lite", sdktranslator.FormatAntigravity, webSearchWorker, true, nil)
		if authA == rawSessionID || authB == rawSessionID || workerB == rawSessionID {
			t.Fatalf("web_search emitted raw incoming sessionId: authA=%q authB=%q workerB=%q", authA, authB, workerB)
		}
		if authA == authB || workerB == authA || workerB == authB {
			t.Fatalf("web_search failed to isolate credentials/subagent: authA=%q authB=%q workerB=%q", authA, authB, workerB)
		}

		authAUnenriched := captureSessionID(t, "auth-a", "execute", "gemini-3.1-flash-lite", sdktranslator.FormatAntigravity, webSearchParent, false, nil)
		authBUnenriched := captureSessionID(t, "auth-b", "execute", "gemini-3.1-flash-lite", sdktranslator.FormatAntigravity, webSearchParent, false, nil)
		if authAUnenriched == rawSessionID || authBUnenriched == rawSessionID || authAUnenriched == authBUnenriched {
			t.Fatalf("unenriched web_search leaked incoming sessionId: authA=%q authB=%q", authAUnenriched, authBUnenriched)
		}

		authNoSession := &cliproxyauth.Auth{ID: "auth-a", Metadata: map[string]any{"project_id": "project-1"}}
		docNoSession := ojson.NewDoc([]byte(`{"requestType":"web_search","request":{"contents":[{"role":"user","parts":[{"text":"weather"}]}],"tools":[{"googleSearch":{}}]}}`))
		_, finalNoSession, errNoSession := executor.buildRequestDoc(context.Background(), authNoSession, "token", "gemini-3.1-flash-lite", docNoSession, false, "", "https://example.com", "-123456789")
		if errNoSession != nil {
			t.Fatalf("buildRequestDoc web_search without incoming sessionId error: %v", errNoSession)
		}
		if ojson.GetBytes(finalNoSession, "request.sessionId").Exists() {
			t.Fatalf("web_search without incoming sessionId should not synthesize request.sessionId: %s", string(finalNoSession))
		}
	})

	t.Run("payload override and filter remain final barrier with auth ID", func(t *testing.T) {
		captureWithConfig := func(t *testing.T, cfg *config.Config) []byte {
			t.Helper()
			execWithCfg := NewAntigravityExecutor(cfg)
			var capturedBody []byte
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				var errRead error
				capturedBody, errRead = io.ReadAll(req.Body)
				if errRead != nil {
					return nil, errRead
				}
				return &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":400,"message":"captured"}}`)),
				}, nil
			}))
			auth := &cliproxyauth.Auth{
				ID: "auth-a",
				Metadata: map[string]any{
					"access_token": "token",
					"expired":      time.Now().Add(2 * time.Hour).Format(time.RFC3339),
					"project_id":   "project-1",
				},
			}
			req, opts := cliproxysession.Enrich(
				cliproxyexecutor.Request{Model: "gemini-3.6-flash-high", Payload: parentGeminiPayload},
				cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, ResponseFormat: sdktranslator.FormatGemini},
			)
			_, _ = execWithCfg.Execute(ctx, auth, req, opts)
			if len(capturedBody) == 0 {
				t.Fatalf("expected upstream request body to be captured")
			}
			return capturedBody
		}

		overrideBody := captureWithConfig(t, &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-*"}},
				Params: map[string]any{"sessionId": "-42"},
			}},
		}})
		if got := ojson.GetBytes(overrideBody, "request.sessionId").String(); got != "-42" {
			t.Fatalf("payload override request.sessionId = %q, want -42", got)
		}

		filterBody := captureWithConfig(t, &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-*"}},
				Params: []string{"sessionId"},
			}},
		}})
		if !ojson.GetBytes(filterBody, "request.contents").Exists() {
			t.Fatalf("expected filtered upstream request to retain request.contents: %s", string(filterBody))
		}
		if ojson.GetBytes(filterBody, "request.sessionId").Exists() {
			t.Fatalf("payload filter did not remove request.sessionId: %s", string(filterBody))
		}
	})
}

// TestAntigravityPrepareRequestAuth_DiscoveryTransportErrorIsNotClientFault
// verifies that a project-discovery failure without an upstream HTTP status
// (for example a proxy connect error) is reported as a transient transport
// problem rather than an invalid-request 400, so the conductor does not halt
// credential rotation on a request that could succeed on another credential.
func TestAntigravityPrepareRequestAuth_DiscoveryTransportErrorIsNotClientFault(t *testing.T) {
	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{
		"access_token": "token",
		"expired":      time.Now().Add(1 * time.Hour).Format(time.RFC3339),
	}}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return nil, errors.New("proxy connect: connection refused")
	}))

	_, err := executor.PrepareRequestAuth(ctx, auth)
	if err == nil {
		t.Fatalf("PrepareRequestAuth should fail on transport error")
	}
	status, ok := err.(interface{ StatusCode() int })
	if !ok {
		t.Fatalf("error should expose StatusCode(), got %T (%v)", err, err)
	}
	if got := status.StatusCode(); got == http.StatusBadRequest {
		t.Fatalf("status code = %d, transport failure must not masquerade as invalid-request 400", got)
	}
}

// TestAntigravityPrepareRequestAuth_MissingRefreshTokenIsNotUpstreamAttempt
// verifies that a credential missing a refresh token fails as a local
// preparation error and does not mark an upstream attempt, so it cannot
// outrank a genuine upstream rejection recorded earlier in the round.
func TestAntigravityPrepareRequestAuth_MissingRefreshTokenIsNotUpstreamAttempt(t *testing.T) {
	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{
		// access_token present but already expired and no refresh_token: the
		// credential fails locally before any HTTP request is issued.
		"access_token": "expired-token",
		"expired":      time.Now().Add(-1 * time.Hour).Format(time.RFC3339),
	}}
	ctx := cliproxyexecutor.WithUpstreamAttemptTracker(context.Background())

	_, err := executor.PrepareRequestAuth(ctx, auth)
	if err == nil {
		t.Fatalf("PrepareRequestAuth should fail without refresh token")
	}
	if cliproxyexecutor.UpstreamAttempted(ctx) {
		t.Fatalf("missing refresh token must not mark an upstream attempt")
	}
}

// TestAntigravityPrepareRequestAuth_OAuthRefreshFailureMarksUpstreamAttempt
// verifies that a genuine upstream rejection during OAuth token refresh (e.g.
// a 403 from the token endpoint) marks the request's upstream-attempt tracker,
// so the conductor can attribute it as a real upstream error that outranks
// later local credential-preparation failures.
func TestAntigravityPrepareRequestAuth_OAuthRefreshFailureMarksUpstreamAttempt(t *testing.T) {
	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{
		// expired access token + refresh token: forces the OAuth refresh path,
		// which performs a real upstream HTTP call that fails with 403.
		"access_token":  "expired-token",
		"refresh_token": "refresh-token",
		"expired":       time.Now().Add(-1 * time.Hour).Format(time.RFC3339),
	}}
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":"access_denied"}`)),
		}, nil
	}))
	ctx = cliproxyexecutor.WithUpstreamAttemptTracker(ctx)

	_, err := executor.PrepareRequestAuth(ctx, auth)
	if err == nil {
		t.Fatalf("PrepareRequestAuth should fail on upstream 403 during refresh")
	}
	if !cliproxyexecutor.UpstreamAttempted(ctx) {
		t.Fatalf("upstream refresh 403 should mark the upstream attempt tracker")
	}
}

// TestAntigravityPrepareRequestAuth_SharedRefreshFailureMarksEachTracker
// verifies that when concurrent requests share one singleflight OAuth refresh
// that fails upstream, EACH request's own upstream-attempt tracker is marked —
// not only the tracker of the request that led the flight.
func TestAntigravityPrepareRequestAuth_SharedRefreshFailureMarksEachTracker(t *testing.T) {
	executor := &AntigravityExecutor{}
	newAuth := func() *cliproxyauth.Auth {
		return &cliproxyauth.Auth{Metadata: map[string]any{
			"access_token":  "expired-token",
			"refresh_token": "shared-refresh-token",
			"expired":       time.Now().Add(-1 * time.Hour).Format(time.RFC3339),
		}}
	}
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		// Slow enough that both callers join the same singleflight refresh.
		time.Sleep(50 * time.Millisecond)
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":"access_denied"}`)),
		}, nil
	})
	newCtx := func() context.Context {
		c := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
		return cliproxyexecutor.WithUpstreamAttemptTracker(c)
	}

	ctxA, ctxB := newCtx(), newCtx()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = executor.PrepareRequestAuth(ctxA, newAuth()) }()
	go func() { defer wg.Done(); _, _ = executor.PrepareRequestAuth(ctxB, newAuth()) }()
	wg.Wait()

	if !cliproxyexecutor.UpstreamAttempted(ctxA) {
		t.Fatalf("request A tracker was not marked on shared upstream refresh failure")
	}
	if !cliproxyexecutor.UpstreamAttempted(ctxB) {
		t.Fatalf("request B tracker was not marked on shared upstream refresh failure")
	}
}

func TestGenerateStableSessionID_ScansAllUserPartsForMultimodalTurn1(t *testing.T) {
	t.Parallel()

	turn1Inline := []byte(`{
		"request": {
			"contents": [
				{
					"role": "user",
					"parts": [
						{"inlineData": {"mimeType": "image/png", "data": "aGVsbG8="}},
						{"text": "describe this"}
					]
				}
			]
		}
	}`)
	turn1And2Inline := []byte(`{
		"request": {
			"contents": [
				{
					"role": "user",
					"parts": [
						{"inlineData": {"mimeType": "image/png", "data": "aGVsbG8="}},
						{"text": "describe this"}
					]
				},
				{
					"role": "model",
					"parts": [{"text": "It is a diagram."}]
				},
				{
					"role": "user",
					"parts": [{"text": "now summarize it"}]
				}
			]
		}
	}`)
	turn1Plain := []byte(`{
		"request": {
			"contents": [
				{
					"role": "user",
					"parts": [{"text": "describe this"}]
				}
			]
		}
	}`)

	idTurn1 := generateStableSessionID(turn1Inline)
	idTurn1And2 := generateStableSessionID(turn1And2Inline)
	idPlain := generateStableSessionID(turn1Plain)
	if idTurn1 != idPlain {
		t.Fatalf("multimodal turn 1 sessionId = %q, want deterministic hash %q matching text part", idTurn1, idPlain)
	}
	if idTurn1 != idTurn1And2 {
		t.Fatalf("sessionId changed between turn 1 (%q) and turn 2 (%q)", idTurn1, idTurn1And2)
	}

	turn1FileAndEmpty := []byte(`{
		"request": {
			"contents": [
				{
					"role": "user",
					"parts": [
						{"fileData": {"mimeType": "application/pdf", "fileUri": "gs://bucket/doc.pdf"}},
						{"text": ""},
						{"text": "summarize pdf"}
					]
				}
			]
		}
	}`)
	turn1And2FileAndEmpty := []byte(`{
		"request": {
			"contents": [
				{
					"role": "user",
					"parts": [
						{"fileData": {"mimeType": "application/pdf", "fileUri": "gs://bucket/doc.pdf"}},
						{"text": ""},
						{"text": "summarize pdf"}
					]
				},
				{
					"role": "model",
					"parts": [{"text": "Summary."}]
				},
				{
					"role": "user",
					"parts": [{"text": "details please"}]
				}
			]
		}
	}`)

	docTurn1 := ojson.NewDoc(turn1FileAndEmpty)
	docTurn1And2 := ojson.NewDoc(turn1And2FileAndEmpty)
	authATurn1 := generateStableSessionIDDocForAuth(docTurn1, "auth-a")
	authATurn2 := generateStableSessionIDDocForAuth(docTurn1And2, "auth-a")
	authBTurn1 := generateStableSessionIDDocForAuth(docTurn1, "auth-b")
	if authATurn1 != authATurn2 {
		t.Fatalf("auth-scoped multimodal sessionId changed between turn 1 (%q) and turn 2 (%q)", authATurn1, authATurn2)
	}
	if authATurn1 == authBTurn1 {
		t.Fatalf("different authIDs produced identical multimodal sessionId %q", authATurn1)
	}
}

func TestAntigravityBuildRequest_CaseInsensitiveClaudeModel(t *testing.T) {
	t.Parallel()

	payload := []byte(`{
		"request": {
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {"maxOutputTokens": 2048},
			"tools": [
				{
					"functionDeclarations": [
						{
							"name": "pick_item",
							"parametersJsonSchema": {
								"type": "object",
								"properties": {
									"item": {
										"anyOf": [
											{"type": "string"},
											{"type": "object", "properties": {"image": {"type": "string"}}},
											{"type": "object", "properties": {"audio": {"type": "string"}}}
										]
									}
								}
							}
						},
						{
							"name": "ping",
							"parameters": {"type": "object"}
						}
					]
				}
			]
		}
	}`)

	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "project-1"}}
	for _, modelName := range []string{"Claude-Sonnet-5-5", "CLAUDE-OPUS-5-5"} {
		t.Run(modelName, func(t *testing.T) {
			doc := ojson.NewDoc(payload)
			_, finalPayload, errBuild := executor.buildRequestDoc(context.Background(), auth, "token", modelName, doc, false, "", "https://example.com")
			if errBuild != nil {
				t.Fatalf("buildRequestDoc(%q) error: %v", modelName, errBuild)
			}
			if got := ojson.GetBytes(finalPayload, "request.toolConfig.functionCallingConfig.mode").String(); got != "VALIDATED" {
				t.Fatalf("model %q: mode = %q, want VALIDATED", modelName, got)
			}
			if got := ojson.GetBytes(finalPayload, "request.generationConfig.maxOutputTokens").Int(); got != 2048 {
				t.Fatalf("model %q: maxOutputTokens = %d, want 2048", modelName, got)
			}
			firstParams := ojson.GetBytes(finalPayload, "request.tools.0.functionDeclarations.0.parameters")
			if !firstParams.Exists() {
				t.Fatalf("model %q: expected parameters after parametersJsonSchema rename", modelName)
			}
			if firstParams.Get("properties.item.anyOf").Exists() {
				t.Fatalf("model %q: expected Claude multi-branch anyOf union to be flattened, got %s", modelName, firstParams.Raw)
			}
			secondParams := ojson.GetBytes(finalPayload, "request.tools.0.functionDeclarations.1.parameters")
			if !secondParams.Get("properties.reason").Exists() {
				t.Fatalf("model %q: expected Antigravity placeholder property on empty object schema, got %s", modelName, secondParams.Raw)
			}
		})
	}
}

func TestAntigravityBuildRequest_CaseInsensitiveClaudeCapsMaxOutputTokens(t *testing.T) {
	t.Parallel()

	payload := []byte(`{
		"request": {
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {"maxOutputTokens": 100000}
		}
	}`)

	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "project-1"}}
	for _, modelName := range []string{"claude-sonnet-4-6", "Claude-Sonnet-4-6"} {
		t.Run(modelName, func(t *testing.T) {
			doc := ojson.NewDoc(payload)
			_, finalPayload, errBuild := executor.buildRequestDoc(context.Background(), auth, "token", modelName, doc, false, "", "https://example.com")
			if errBuild != nil {
				t.Fatalf("buildRequestDoc(%q) error: %v", modelName, errBuild)
			}
			if got := ojson.GetBytes(finalPayload, "request.generationConfig.maxOutputTokens").Int(); got != 64000 {
				t.Fatalf("model %q: maxOutputTokens = %d, want capped 64000", modelName, got)
			}
		})
	}
}

func TestAntigravityBuildRequest_ThinkingGroupPreservesSmallerMaxOutputTokensAndClampsBudget(t *testing.T) {
	for _, tc := range []struct {
		name, budgetPath, payload string
		wantMax, wantBudget       int64
	}{
		{"camel case budget with smaller caller limit", "thinkingBudget", `{"maxOutputTokens":32000,"thinkingConfig":{"thinkingBudget":40000}}`, 32000, 31999},
		{"snake case output and budget with smaller caller limit", "thinking_budget", `{"max_output_tokens":32000,"thinkingConfig":{"thinking_budget":40000}}`, 32000, 31999},
		{"caller limit above group cap", "thinkingBudget", `{"maxOutputTokens":70000,"thinkingConfig":{"thinkingBudget":68000}}`, 65536, 65535},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generationConfig":` + tc.payload + `}}`)
			executor := &AntigravityExecutor{}
			auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "project-1"}}
			selection := cliproxyauth.AntigravityModelSelection{ID: "claude-sonnet-4-6-high", MaxOutputTokens: 65536}
			doc := ojson.NewDoc(payload)
			_, finalPayload, errBuild := executor.buildRequestForModelDoc(context.Background(), auth, "token", selection, doc, false, "", "https://example.com")
			if errBuild != nil {
				t.Fatalf("buildRequestForModelDoc error: %v", errBuild)
			}
			if got := ojson.GetBytes(finalPayload, "request.generationConfig.max_output_tokens"); got.Exists() {
				t.Fatalf("max_output_tokens alias remains in final payload: %s", finalPayload)
			}
			if got := ojson.GetBytes(finalPayload, "request.generationConfig.maxOutputTokens").Int(); got != tc.wantMax {
				t.Fatalf("maxOutputTokens = %d, want %d", got, tc.wantMax)
			}
			if got := ojson.GetBytes(finalPayload, "request.generationConfig.thinkingConfig."+tc.budgetPath).Int(); got != tc.wantBudget {
				t.Fatalf("%s = %d, want %d", tc.budgetPath, got, tc.wantBudget)
			}
		})
	}
}

func TestAntigravityBuildRequest_CapsThinkingBudgetWithMaxOutputTokens(t *testing.T) {
	t.Parallel()

	payload := []byte(`{
		"request": {
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {
				"maxOutputTokens": 100000,
				"thinkingConfig": {"thinkingBudget": 64000}
			}
		}
	}`)

	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "project-1"}}
	for _, modelName := range []string{"claude-sonnet-4-6", "Claude-Sonnet-4-6", "claude-opus-4-6-thinking"} {
		t.Run(modelName, func(t *testing.T) {
			doc := ojson.NewDoc(payload)
			_, finalPayload, errBuild := executor.buildRequestDoc(context.Background(), auth, "token", modelName, doc, false, "", "https://example.com")
			if errBuild != nil {
				t.Fatalf("buildRequestDoc(%q) error: %v", modelName, errBuild)
			}
			if got := ojson.GetBytes(finalPayload, "request.generationConfig.maxOutputTokens").Int(); got != 64000 {
				t.Fatalf("model %q: maxOutputTokens = %d, want capped 64000", modelName, got)
			}
			if got := ojson.GetBytes(finalPayload, "request.generationConfig.thinkingConfig.thinkingBudget").Int(); got != 63999 {
				t.Fatalf("model %q: thinkingBudget = %d, want 63999", modelName, got)
			}
		})
	}
}

func TestAntigravityBuildRequest_SnakeCaseMaxOutputTokensAboveCatalogLimit(t *testing.T) {
	t.Parallel()

	payload := []byte(`{
		"request": {
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {
				"max_output_tokens": 70000,
				"thinkingConfig": {"thinkingBudget": 64000}
			}
		}
	}`)

	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "project-1"}}
	doc := ojson.NewDoc(payload)
	_, finalPayload, errBuild := executor.buildRequestDoc(context.Background(), auth, "token", "claude-sonnet-4-6", doc, false, "", "https://example.com")
	if errBuild != nil {
		t.Fatalf("buildRequestDoc() error: %v", errBuild)
	}
	if got := ojson.GetBytes(finalPayload, "request.generationConfig.max_output_tokens"); got.Exists() {
		t.Fatalf("max_output_tokens alias remains in final payload: %s", finalPayload)
	}
	if got := ojson.GetBytes(finalPayload, "request.generationConfig.maxOutputTokens").Int(); got != 64000 {
		t.Fatalf("maxOutputTokens = %d, want 64000; body=%s", got, finalPayload)
	}
	if got := ojson.GetBytes(finalPayload, "request.generationConfig.thinkingConfig.thinkingBudget").Int(); got != 63999 {
		t.Fatalf("thinkingBudget = %d, want 63999; body=%s", got, finalPayload)
	}
}

func TestAntigravityBuildRequest_ClaudeCanonicalizesToolConfigBeforeValidated(t *testing.T) {
	t.Parallel()

	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "project-1"}}

	cases := []struct {
		name               string
		model              string
		payload            string
		wantAllowedFn      string
		wantIncludeServer  bool
		checkIncludeServer bool
	}{
		{
			name:               "snake_case_tool_config_and_function_calling_config",
			model:              "claude-opus-5-5-high",
			payload:            `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tool_config":{"include_server_side_tool_invocations":false,"function_calling_config":{"mode":"AUTO","allowed_function_names":["bash"]}}}}`,
			wantAllowedFn:      "bash",
			wantIncludeServer:  false,
			checkIncludeServer: true,
		},
		{
			name:          "snake_case_tool_config_camel_functionCallingConfig",
			model:         "claude-sonnet-4-6",
			payload:       `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tool_config":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["read_file"]}}}}`,
			wantAllowedFn: "read_file",
		},
		{
			name:          "camel_toolConfig_snake_function_calling_config",
			model:         "claude-sonnet-4-6",
			payload:       `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":{"function_calling_config":{"mode":"AUTO","allowed_function_names":["grep"]}}}}`,
			wantAllowedFn: "grep",
		},
		{
			name:          "duplicate_tool_config_and_toolConfig_deduplicated",
			model:         "claude-sonnet-4-6",
			payload:       `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tool_config":{"function_calling_config":{"mode":"AUTO"}},"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["bash"]}}}}`,
			wantAllowedFn: "bash",
		},
		{
			name:               "duplicate_containers_preserve_snake_allowed_function_names_and_siblings",
			model:              "claude-sonnet-4-6",
			payload:            `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tool_config":{"include_server_side_tool_invocations":false,"function_calling_config":{"mode":"ANY","allowed_function_names":["read_file"]}},"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}}}}`,
			wantAllowedFn:      "read_file",
			wantIncludeServer:  false,
			checkIncludeServer: true,
		},
		{
			name:          "duplicate_function_calling_configs_inside_toolConfig_preserve_snake_allowlist",
			model:         "claude-sonnet-4-6",
			payload:       `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"toolConfig":{"functionCallingConfig":{"mode":"AUTO"},"function_calling_config":{"mode":"ANY","allowed_function_names":["grep"]}}}}`,
			wantAllowedFn: "grep",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(tc.payload)
			_, finalPayload, errBuild := executor.buildRequestDoc(context.Background(), auth, "token", tc.model, doc, false, "", "https://example.com")
			if errBuild != nil {
				t.Fatalf("buildRequestDoc(%q) error: %v", tc.model, errBuild)
			}
			if ojson.GetBytes(finalPayload, "request.tool_config").Exists() {
				t.Fatalf("emitted duplicate proto-JSON request.tool_config alongside request.toolConfig: %s", finalPayload)
			}
			if ojson.GetBytes(finalPayload, "request.toolConfig.function_calling_config").Exists() {
				t.Fatalf("emitted duplicate proto-JSON function_calling_config alongside functionCallingConfig: %s", finalPayload)
			}
			if got := ojson.GetBytes(finalPayload, "request.toolConfig.functionCallingConfig.mode").String(); got != "VALIDATED" {
				t.Fatalf("request.toolConfig.functionCallingConfig.mode = %q, want VALIDATED; body=%s", got, finalPayload)
			}
			if tc.wantAllowedFn != "" {
				allowedCamel := ojson.GetBytes(finalPayload, "request.toolConfig.functionCallingConfig.allowedFunctionNames.0").String()
				allowedSnake := ojson.GetBytes(finalPayload, "request.toolConfig.functionCallingConfig.allowed_function_names.0").String()
				if allowedCamel != tc.wantAllowedFn && allowedSnake != tc.wantAllowedFn {
					t.Fatalf("allowed function name lost: camel=%q snake=%q want=%q; body=%s", allowedCamel, allowedSnake, tc.wantAllowedFn, finalPayload)
				}
			}
			if tc.checkIncludeServer {
				inc := ojson.GetBytes(finalPayload, "request.toolConfig.include_server_side_tool_invocations")
				if !inc.Exists() || inc.Bool() != tc.wantIncludeServer {
					t.Fatalf("include_server_side_tool_invocations = %s, want %t; body=%s", inc.Raw, tc.wantIncludeServer, finalPayload)
				}
			}
		})
	}

	t.Run("duplicate_containers_camelCase_fields_take_precedence_without_alias_duplication", func(t *testing.T) {
		payload := `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tool_config":{"include_server_side_tool_invocations":false,"function_calling_config":{"mode":"ANY","allowed_function_names":["read_file"]}},"toolConfig":{"includeServerSideToolInvocations":true,"functionCallingConfig":{"mode":"AUTO","allowedFunctionNames":["bash"]}}}}`
		doc := ojson.NewDocString(payload)
		_, finalPayload, errBuild := executor.buildRequestDoc(context.Background(), auth, "token", "claude-sonnet-4-6", doc, false, "", "https://example.com")
		if errBuild != nil {
			t.Fatalf("buildRequestDoc() error: %v", errBuild)
		}
		if ojson.GetBytes(finalPayload, "request.tool_config").Exists() {
			t.Fatalf("unexpected request.tool_config: %s", finalPayload)
		}
		if ojson.GetBytes(finalPayload, "request.toolConfig.include_server_side_tool_invocations").Exists() {
			t.Fatalf("unexpected duplicate snake_case include_server_side_tool_invocations: %s", finalPayload)
		}
		if ojson.GetBytes(finalPayload, "request.toolConfig.functionCallingConfig.allowed_function_names").Exists() {
			t.Fatalf("unexpected duplicate snake_case allowed_function_names: %s", finalPayload)
		}
		if got := ojson.GetBytes(finalPayload, "request.toolConfig.includeServerSideToolInvocations"); !got.Exists() || !got.Bool() {
			t.Fatalf("includeServerSideToolInvocations = %s, want true; body=%s", got.Raw, finalPayload)
		}
		if got := ojson.GetBytes(finalPayload, "request.toolConfig.functionCallingConfig.allowedFunctionNames.0").String(); got != "bash" {
			t.Fatalf("allowedFunctionNames.0 = %q, want bash; body=%s", got, finalPayload)
		}
		if got := ojson.GetBytes(finalPayload, "request.toolConfig.functionCallingConfig.mode").String(); got != "VALIDATED" {
			t.Fatalf("mode = %q, want VALIDATED; body=%s", got, finalPayload)
		}
	})
}

func TestAntigravityBuildRequest_NonClaudeStripsAllMaxOutputTokenAliases(t *testing.T) {
	t.Parallel()

	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "project-1"}}

	cases := []struct {
		name              string
		payload           string
		wantGenConfigGone bool
		wantTemperature   float64
		checkTemperature  bool
	}{
		{
			name:              "snake_container_snake_key_only",
			payload:           `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generation_config":{"max_output_tokens":4096}}}`,
			wantGenConfigGone: true,
		},
		{
			name:             "snake_container_snake_key_preserves_siblings",
			payload:          `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generation_config":{"max_output_tokens":4096,"temperature":0.7}}}`,
			wantTemperature:  0.7,
			checkTemperature: true,
		},
		{
			name:              "snake_container_camel_key_only",
			payload:           `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generation_config":{"maxOutputTokens":4096}}}`,
			wantGenConfigGone: true,
		},
		{
			name:             "camel_container_snake_key",
			payload:          `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"max_output_tokens":4096,"temperature":0.3}}}`,
			wantTemperature:  0.3,
			checkTemperature: true,
		},
		{
			name:             "camel_container_camel_key",
			payload:          `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":4096,"temperature":0.5}}}`,
			wantTemperature:  0.5,
			checkTemperature: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(tc.payload)
			_, finalPayload, errBuild := executor.buildRequestDoc(context.Background(), auth, "token", "gemini-4-hydrogen-high", doc, false, "", "https://example.com")
			if errBuild != nil {
				t.Fatalf("buildRequestDoc() error: %v", errBuild)
			}
			for _, path := range []string{
				"request.generationConfig.maxOutputTokens",
				"request.generationConfig.max_output_tokens",
				"request.generation_config.maxOutputTokens",
				"request.generation_config.max_output_tokens",
			} {
				if ojson.GetBytes(finalPayload, path).Exists() {
					t.Fatalf("%s was not stripped on non-Claude model: %s", path, finalPayload)
				}
			}
			if tc.wantGenConfigGone && ojson.GetBytes(finalPayload, "request.generation_config").Exists() {
				t.Fatalf("empty request.generation_config should be pruned: %s", finalPayload)
			}
			if tc.checkTemperature {
				tempCamel := ojson.GetBytes(finalPayload, "request.generationConfig.temperature")
				tempSnake := ojson.GetBytes(finalPayload, "request.generation_config.temperature")
				if (!tempCamel.Exists() || tempCamel.Float() != tc.wantTemperature) && (!tempSnake.Exists() || tempSnake.Float() != tc.wantTemperature) {
					t.Fatalf("temperature sibling lost (want %v): %s", tc.wantTemperature, finalPayload)
				}
			}
		})
	}

	t.Run("mixed_generationConfig_and_generation_config_merged_without_duplication", func(t *testing.T) {
		payload := `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}},"generation_config":{"max_output_tokens":4096,"temperature":0.7}}}`
		doc := ojson.NewDocString(payload)
		_, finalPayload, errBuild := executor.buildRequestDoc(context.Background(), auth, "token", "gemini-4-hydrogen-high", doc, false, "", "https://example.com")
		if errBuild != nil {
			t.Fatalf("buildRequestDoc() error: %v", errBuild)
		}
		if ojson.GetBytes(finalPayload, "request.generation_config").Exists() {
			t.Fatalf("emitted duplicate request.generation_config alongside request.generationConfig: %s", finalPayload)
		}
		for _, path := range []string{
			"request.generationConfig.maxOutputTokens",
			"request.generationConfig.max_output_tokens",
		} {
			if ojson.GetBytes(finalPayload, path).Exists() {
				t.Fatalf("%s was not stripped on non-Claude model: %s", path, finalPayload)
			}
		}
		if got := ojson.GetBytes(finalPayload, "request.generationConfig.temperature").Float(); got != 0.7 {
			t.Fatalf("temperature = %v, want 0.7; body=%s", got, finalPayload)
		}
		if got := ojson.GetBytes(finalPayload, "request.generationConfig.thinkingConfig.thinkingLevel").String(); got != "HIGH" {
			t.Fatalf("thinkingLevel = %q, want HIGH; body=%s", got, finalPayload)
		}
	})
}

func TestAntigravityBuildRequest_SnakeCaseGenerationConfigMaxOutputTokensCapped(t *testing.T) {
	t.Parallel()

	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "project-1"}}

	t.Run("catalog_limit_caps_snake_case_generation_config", func(t *testing.T) {
		payload := `{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generation_config":{"max_output_tokens":70000,"temperature":0.5,"thinking_config":{"thinking_budget":64000}}}}`
		doc := ojson.NewDocString(payload)
		_, finalPayload, errBuild := executor.buildRequestDoc(context.Background(), auth, "token", "claude-sonnet-4-6", doc, false, "", "https://example.com")
		if errBuild != nil {
			t.Fatalf("buildRequestDoc() error: %v", errBuild)
		}
		if ojson.GetBytes(finalPayload, "request.generation_config").Exists() {
			t.Fatalf("emitted duplicate request.generation_config alongside request.generationConfig: %s", finalPayload)
		}
		if ojson.GetBytes(finalPayload, "request.generationConfig.max_output_tokens").Exists() {
			t.Fatalf("max_output_tokens alias remains in final payload: %s", finalPayload)
		}
		if got := ojson.GetBytes(finalPayload, "request.generationConfig.maxOutputTokens").Int(); got != 64000 {
			t.Fatalf("maxOutputTokens = %d, want 64000; body=%s", got, finalPayload)
		}
		if got := ojson.GetBytes(finalPayload, "request.generationConfig.temperature").Float(); got != 0.5 {
			t.Fatalf("temperature = %v, want 0.5; body=%s", got, finalPayload)
		}
		if got := ojson.GetBytes(finalPayload, "request.generationConfig.thinking_config.thinking_budget").Int(); got != 63999 {
			t.Fatalf("thinking_budget = %d, want 63999; body=%s", got, finalPayload)
		}
	})

	t.Run("thinking_group_preserves_smaller_snake_case_generation_config_limit", func(t *testing.T) {
		payload := `{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}],"generation_config":{"max_output_tokens":32000,"temperature":0.3,"thinking_config":{"thinking_budget":40000}}}}`
		selection := cliproxyauth.AntigravityModelSelection{ID: "claude-sonnet-4-6-high", MaxOutputTokens: 65536}
		doc := ojson.NewDocString(payload)
		_, finalPayload, errBuild := executor.buildRequestForModelDoc(context.Background(), auth, "token", selection, doc, false, "", "https://example.com")
		if errBuild != nil {
			t.Fatalf("buildRequestForModelDoc() error: %v", errBuild)
		}
		if ojson.GetBytes(finalPayload, "request.generation_config").Exists() {
			t.Fatalf("emitted duplicate request.generation_config alongside request.generationConfig: %s", finalPayload)
		}
		if got := ojson.GetBytes(finalPayload, "request.generationConfig.maxOutputTokens").Int(); got != 32000 {
			t.Fatalf("maxOutputTokens = %d, want 32000; body=%s", got, finalPayload)
		}
		if got := ojson.GetBytes(finalPayload, "request.generationConfig.temperature").Float(); got != 0.3 {
			t.Fatalf("temperature = %v, want 0.3; body=%s", got, finalPayload)
		}
		if got := ojson.GetBytes(finalPayload, "request.generationConfig.thinking_config.thinking_budget").Int(); got != 31999 {
			t.Fatalf("thinking_budget = %d, want 31999; body=%s", got, finalPayload)
		}
	})
}

func TestAntigravityBuildRequest_CaseInsensitiveGeminiProAndImageModels(t *testing.T) {
	t.Parallel()

	executor := &AntigravityExecutor{}
	auth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "project-1"}}

	proPayload := []byte(`{
		"request": {
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"generationConfig": {"maxOutputTokens": 2048},
			"tools": [
				{
					"functionDeclarations": [
						{
							"name": "pick_item",
							"parameters": {
								"type": "object",
								"properties": {
									"item": {
										"anyOf": [
											{"type": "string"},
											{"type": "object", "properties": {"image": {"type": "string"}}},
											{"type": "object", "properties": {"audio": {"type": "string"}}}
										]
									}
								}
							}
						},
						{
							"name": "ping",
							"parameters": {"type": "object"}
						}
					]
				}
			]
		}
	}`)

	for _, modelName := range []string{"Gemini-3-Pro", "Gemini-3.1-Pro"} {
		t.Run(modelName, func(t *testing.T) {
			doc := ojson.NewDoc(proPayload)
			_, finalPayload, errBuild := executor.buildRequestDoc(context.Background(), auth, "token", modelName, doc, false, "", "https://example.com")
			if errBuild != nil {
				t.Fatalf("buildRequestDoc(%q) error: %v", modelName, errBuild)
			}
			if ojson.GetBytes(finalPayload, "request.toolConfig.functionCallingConfig.mode").Exists() {
				t.Fatalf("model %q: unexpected VALIDATED mode on Gemini model", modelName)
			}
			if ojson.GetBytes(finalPayload, "request.generationConfig.maxOutputTokens").Exists() {
				t.Fatalf("model %q: maxOutputTokens should be removed for non-Claude model", modelName)
			}
			firstParams := ojson.GetBytes(finalPayload, "request.tools.0.functionDeclarations.0.parameters")
			if got := len(firstParams.Get("properties.item.anyOf").Array()); got != 3 {
				t.Fatalf("model %q: expected preserved 3-branch anyOf union, got %d (%s)", modelName, got, firstParams.Raw)
			}
			secondParams := ojson.GetBytes(finalPayload, "request.tools.0.functionDeclarations.1.parameters")
			if !secondParams.Get("properties.reason").Exists() {
				t.Fatalf("model %q: expected Antigravity placeholder property on empty object schema, got %s", modelName, secondParams.Raw)
			}
		})
	}

	t.Run("Gemini-3.1-Flash-Image", func(t *testing.T) {
		doc := ojson.NewDoc([]byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"draw a cat"}]}]}}`))
		_, finalPayload, errBuild := executor.buildRequestDoc(context.Background(), auth, "token", "Gemini-3.1-Flash-Image", doc, false, "", "https://example.com")
		if errBuild != nil {
			t.Fatalf("buildRequestDoc image model error: %v", errBuild)
		}
		if got := ojson.GetBytes(finalPayload, "requestType").String(); got != "image_gen" {
			t.Fatalf("requestType = %q, want image_gen", got)
		}
		if got := ojson.GetBytes(finalPayload, "requestId").String(); !strings.HasPrefix(got, "image_gen/") {
			t.Fatalf("requestId = %q, want image_gen/ prefix", got)
		}
		if ojson.GetBytes(finalPayload, "request.sessionId").Exists() {
			t.Fatalf("image model request should not set request.sessionId: %s", string(finalPayload))
		}
	})
}

func TestAntigravityExecute_CaseInsensitiveGeminiRouteToStreamHelper(t *testing.T) {
	t.Parallel()

	for _, modelName := range []string{"Gemini-3-Pro", "Gemini-3.1-Flash-Image"} {
		t.Run(modelName, func(t *testing.T) {
			var capturedPath string
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				capturedPath = req.URL.Path
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader("data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}}\n\n")),
				}, nil
			})
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
			executor := &AntigravityExecutor{cfg: &config.Config{}}
			auth := &cliproxyauth.Auth{
				ID: "auth-case-route",
				Metadata: map[string]any{
					"access_token": "token",
					"expired":      time.Now().Add(2 * time.Hour).Format(time.RFC3339),
					"project_id":   "project-1",
				},
			}
			req := cliproxyexecutor.Request{
				Model:   modelName,
				Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatGemini,
				ResponseFormat: sdktranslator.FormatGemini,
			}

			_, errExec := executor.Execute(ctx, auth, req, opts)
			if errExec != nil {
				t.Fatalf("Execute(%q) error: %v", modelName, errExec)
			}
			if !strings.Contains(capturedPath, "streamGenerateContent") {
				t.Fatalf("Execute(%q) hit path %q, want streamGenerateContent via executeClaudeNonStream", modelName, capturedPath)
			}
		})
	}
}

func TestAntigravitySessionIDDistributionIncludesPositiveAndNegative(t *testing.T) {
	t.Parallel()

	t.Run("generateSessionID emits signed int64 values with both signs", func(t *testing.T) {
		var pos, neg int
		for i := 0; i < 128; i++ {
			val := assertSignedInt64RequestSessionID(t, generateSessionID())
			if val > 0 {
				pos++
			} else if val < 0 {
				neg++
			}
		}
		if pos == 0 || neg == 0 {
			t.Fatalf("generateSessionID produced skewed signs: pos=%d neg=%d", pos, neg)
		}
	})

	t.Run("generateStableSessionIDFromContentsForAuth matches FNV-1a signed int64 with both signs", func(t *testing.T) {
		var unauthPos, unauthNeg int
		var authPos, authNeg int
		for i := 0; i < 64; i++ {
			unauthPrompt := fmt.Sprintf("conversation-%d: explain topic", i)
			unauthDoc := ojson.NewDoc([]byte(fmt.Sprintf(`{"request":{"contents":[{"role":"user","parts":[{"text":%q}]}]}}`, unauthPrompt)))

			unauthID := generateStableSessionIDDocForAuth(unauthDoc, "")
			wantUnauth := helps.HashAntigravitySessionID([]byte(unauthPrompt))
			if unauthID != wantUnauth {
				t.Fatalf("unauthenticated stable sessionId = %q, want %q", unauthID, wantUnauth)
			}
			unauthVal := assertSignedInt64RequestSessionID(t, unauthID)
			if unauthVal > 0 {
				unauthPos++
			} else if unauthVal < 0 {
				unauthNeg++
			}

			// Sequential trailing-digit prompts still avalanche across both signs when auth-scoped.
			authPrompt := fmt.Sprintf("user prompt %d", i)
			authDoc := ojson.NewDoc([]byte(fmt.Sprintf(`{"request":{"contents":[{"role":"user","parts":[{"text":%q}]}]}}`, authPrompt)))
			authID := generateStableSessionIDDocForAuth(authDoc, "auth-a")
			wantAuth := helps.HashAntigravitySessionID([]byte(authPrompt + "\x00auth-a\x00cli-proxy-api:antigravity:content-session"))
			if authID != wantAuth {
				t.Fatalf("auth-scoped stable sessionId = %q, want %q", authID, wantAuth)
			}
			authVal := assertSignedInt64RequestSessionID(t, authID)
			if authVal > 0 {
				authPos++
			} else if authVal < 0 {
				authNeg++
			}
		}
		if unauthPos == 0 || unauthNeg == 0 {
			t.Fatalf("unauthenticated generateStableSessionIDDocForAuth produced skewed signs: pos=%d neg=%d", unauthPos, unauthNeg)
		}
		if authPos == 0 || authNeg == 0 {
			t.Fatalf("auth-scoped generateStableSessionIDDocForAuth produced skewed signs: pos=%d neg=%d", authPos, authNeg)
		}
	})
}

func TestAntigravityAgentSessionIDMatchesFNV1aCascadeIDAndImageGenStepZero(t *testing.T) {
	t.Parallel()

	exec := NewAntigravityExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "auth-fnv-1",
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-fnv-1"},
	}
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)

	req, errReq := exec.buildRequest(context.Background(), auth, "tok", "gemini-4-carbon-high", payload, true, "", "https://example.com", "sess-fnv-1")
	if errReq != nil {
		t.Fatalf("buildRequest error: %v", errReq)
	}
	raw, errRead := io.ReadAll(req.Body)
	if errRead != nil {
		t.Fatalf("read body error: %v", errRead)
	}
	doc := ojson.ParseBytes(raw)
	cascadeID := doc.Get("request.labels.cascade_id").String()
	sessionID := doc.Get("request.sessionId").String()
	wantSessionID := helps.HashAntigravitySessionID([]byte(cascadeID))
	if cascadeID == "" || sessionID != wantSessionID {
		t.Fatalf("request.sessionId=%q != fnv1a64(cascade_id=%q)=%q", sessionID, cascadeID, wantSessionID)
	}

	imgID := generateImageGenRequestID()
	if !strings.HasPrefix(imgID, "image_gen/") || !strings.HasSuffix(imgID, "/0") {
		t.Fatalf("generateImageGenRequestID() = %q, want image_gen/<ts>/<uuid>/0", imgID)
	}
}

func TestAntigravityUsesReasoningReplayCacheExcludesAnthropicAliases(t *testing.T) {
	t.Parallel()

	for _, model := range []string{"claude-sonnet-5-5", "fable-agent", "fable-1-high", "opus-4-6", "sonnet-4-6", "haiku-4-5", "anthropic/agent-1"} {
		if antigravityUsesReasoningReplayCache(model) {
			t.Errorf("antigravityUsesReasoningReplayCache(%q) = true, want false", model)
		}
	}
	for _, model := range []string{"gemini-4-carbon-high", "gemini-3.1-flash"} {
		if !antigravityUsesReasoningReplayCache(model) {
			t.Errorf("antigravityUsesReasoningReplayCache(%q) = false, want true", model)
		}
	}
}

func TestAntigravityRequestHygiene_NEW04(t *testing.T) {
	t.Parallel()

	makeAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:       id,
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token": "token-" + id,
				"expired":      time.Now().Add(2 * time.Hour).Format(time.RFC3339),
				"project_id":   "project-new04",
			},
		}
	}

	t.Run("unary Execute and executeClaudeNonStream strip request.stream while respecting Payload.Override barrier", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			model          string
			sseResponse    bool
			withOverride   bool
			wantStreamAttr bool
		}{
			{name: "unary_gemini_strips_request_stream", model: "gemini-4-carbon-high", sseResponse: false, withOverride: false, wantStreamAttr: false},
			{name: "claude_non_stream_strips_request_stream", model: "fable-1-high", sseResponse: true, withOverride: false, wantStreamAttr: false},
			{name: "unary_gemini_override_wins_after_cleanup", model: "gemini-4-carbon-high", sseResponse: false, withOverride: true, wantStreamAttr: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var capturedBody []byte
				var capturedPath string
				rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
					capturedPath = r.URL.Path
					var errRead error
					capturedBody, errRead = io.ReadAll(r.Body)
					if errRead != nil {
						return nil, errRead
					}
					if tc.sseResponse {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader("data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}` + "\n\n")),
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`)),
					}, nil
				})
				cfg := &config.Config{}
				if tc.withOverride {
					cfg.Payload.Override = []config.PayloadRule{
						{
							Models: []config.PayloadModelRule{{Name: tc.model, Protocol: "antigravity"}},
							Params: map[string]any{"stream": true},
						},
					}
				}
				exec := NewAntigravityExecutor(cfg)
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
				_, errExec := exec.Execute(ctx, makeAuth("auth-stream-strip-"+tc.name), cliproxyexecutor.Request{
					Model:   tc.model,
					Payload: []byte(`{"request":{"stream":true,"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
				})
				if errExec != nil {
					t.Fatalf("Execute() error = %v", errExec)
				}
				if tc.sseResponse && !strings.Contains(capturedPath, "streamGenerateContent") {
					t.Fatalf("Execute(%q) hit path %q, want streamGenerateContent via executeClaudeNonStream", tc.model, capturedPath)
				}
				streamNode := ojson.GetBytesNoCopy(capturedBody, "request.stream")
				if tc.wantStreamAttr {
					if !streamNode.Exists() || !streamNode.Bool() {
						t.Fatalf("expected Payload.Override request.stream=true to survive final barrier; body=%s", capturedBody)
					}
				} else if streamNode.Exists() {
					t.Fatalf("expected request.stream to be stripped; body=%s", capturedBody)
				}
			})
		}
	})

	t.Run("CountTokens deletes snake_case safety_settings tool_config and session_id", func(t *testing.T) {
		var capturedBody []byte
		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			var errRead error
			capturedBody, errRead = io.ReadAll(r.Body)
			if errRead != nil {
				return nil, errRead
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"totalTokens":12}`)),
			}, nil
		})
		exec := NewAntigravityExecutor(&config.Config{})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
		_, errCount := exec.CountTokens(ctx, makeAuth("auth-count-snake"), cliproxyexecutor.Request{
			Model: "gemini-4-carbon-high",
			Payload: []byte(`{
				"request": {
					"safety_settings": [{"category":"HARM_CATEGORY_HATE_SPEECH","threshold":"BLOCK_NONE"}],
					"tool_config": {"function_calling_config":{"mode":"AUTO"}},
					"session_id": "sess-snake-1",
					"contents": [{"role":"user","parts":[{"text":"hi"}]}]
				}
			}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errCount != nil {
			t.Fatalf("CountTokens() error = %v", errCount)
		}
		for _, forbidden := range []string{
			"request.safetySettings",
			"request.safety_settings",
			"request.toolConfig",
			"request.tool_config",
			"request.sessionId",
			"request.session_id",
		} {
			if ojson.GetBytesNoCopy(capturedBody, forbidden).Exists() {
				t.Fatalf("CountTokens leaked %s in body=%s", forbidden, capturedBody)
			}
		}
	})

	t.Run("non-preserve safety_settings and top-level toolConfig/tool_config are cleaned unconditionally", func(t *testing.T) {
		exec := NewAntigravityExecutor(&config.Config{})
		auth := makeAuth("auth-toolconfig-cleanup")
		// Case 1: Both top-level toolConfig/tool_config AND request.toolConfig exist, plus request.safety_settings.
		docBoth := ojson.NewDocString(`{
			"toolConfig": {"functionCallingConfig":{"mode":"ANY"}},
			"tool_config": {"function_calling_config":{"mode":"NONE"}},
			"request": {
				"safety_settings": [{"category":"HARM_CATEGORY_HATE_SPEECH","threshold":"BLOCK_NONE"}],
				"toolConfig": {"functionCallingConfig":{"mode":"AUTO"}},
				"contents": [{"role":"user","parts":[{"text":"hi"}]}]
			}
		}`)
		_, payloadBoth, errBoth := exec.buildRequestDoc(context.Background(), auth, "tok", "gemini-4-carbon-high", docBoth, false, "", "https://example.com")
		if errBoth != nil {
			t.Fatalf("buildRequestDoc(both) error = %v", errBoth)
		}
		for _, forbidden := range []string{"toolConfig", "tool_config", "request.safetySettings", "request.safety_settings"} {
			if ojson.GetBytesNoCopy(payloadBoth, forbidden).Exists() {
				t.Fatalf("expected %s to be deleted; body=%s", forbidden, payloadBoth)
			}
		}
		if got := ojson.GetBytesNoCopy(payloadBoth, "request.toolConfig.functionCallingConfig.mode").String(); got != "AUTO" {
			t.Fatalf("existing request.toolConfig mode = %q, want AUTO preserved; body=%s", got, payloadBoth)
		}

		// Case 2: Only top-level tool_config exists -> promoted to request.toolConfig and top-level deleted.
		docSnake := ojson.NewDocString(`{
			"tool_config": {"function_calling_config":{"mode":"ANY"}},
			"request": {
				"contents": [{"role":"user","parts":[{"text":"hi"}]}]
			}
		}`)
		_, payloadSnake, errSnake := exec.buildRequestDoc(context.Background(), auth, "tok", "gemini-4-carbon-high", docSnake, false, "", "https://example.com")
		if errSnake != nil {
			t.Fatalf("buildRequestDoc(snake) error = %v", errSnake)
		}
		if ojson.GetBytesNoCopy(payloadSnake, "tool_config").Exists() {
			t.Fatalf("top-level tool_config was not deleted; body=%s", payloadSnake)
		}
		if got := ojson.GetBytesNoCopy(payloadSnake, "request.toolConfig.function_calling_config.mode").String(); got != "ANY" {
			t.Fatalf("promoted request.toolConfig mode = %q, want ANY; body=%s", got, payloadSnake)
		}
	})
}

type countingErrorReadBody struct {
	remaining int
	readBytes int
	closed    bool
}

func (b *countingErrorReadBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > b.remaining {
		n = b.remaining
	}
	for i := 0; i < n; i++ {
		p[i] = 'x'
	}
	b.remaining -= n
	b.readBytes += n
	return n, nil
}

func (b *countingErrorReadBody) Close() error {
	b.closed = true
	return nil
}

func TestAntigravityBoundedResponseReads_NEW05(t *testing.T) {
	if antigravityMaxErrorBodyBytes != 1<<20 {
		t.Fatalf("antigravityMaxErrorBodyBytes = %d, want %d (1 MiB)", antigravityMaxErrorBodyBytes, 1<<20)
	}
	if antigravityUnaryMaxResponseBytes != helps.StreamScannerBuffer {
		t.Fatalf("antigravityUnaryMaxResponseBytes = %d, want %d (256 MiB)", antigravityUnaryMaxResponseBytes, helps.StreamScannerBuffer)
	}

	t.Run("non-401 error response read is capped at 1 MiB", func(t *testing.T) {
		body := &countingErrorReadBody{remaining: (1 << 20) + 4096}
		resp := &http.Response{
			StatusCode:    http.StatusBadGateway,
			ContentLength: -1,
			Body:          body,
		}
		data, truncated, errRead := readAntigravityErrorResponseBody(resp)
		if errRead != nil {
			t.Fatalf("readAntigravityErrorResponseBody() error = %v", errRead)
		}
		if !truncated {
			t.Fatal("expected truncated=true when non-401 error exceeds 1 MiB")
		}
		if len(data) != 1<<20 || body.readBytes != 1<<20 {
			t.Fatalf("read len=%d readBytes=%d, want %d", len(data), body.readBytes, 1<<20)
		}
		if !body.closed {
			t.Fatal("expected response body to be closed")
		}
	})

	t.Run("unary 2xx response exceeding cap returns 502 without unbounded read", func(t *testing.T) {
		oversizedBody := &countingErrorReadBody{remaining: 4096}
		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: -1,
				Header:        http.Header{"Content-Type": []string{"application/json"}},
				Body:          oversizedBody,
			}, nil
		})
		exec := NewAntigravityExecutor(&config.Config{})
		exec.unaryMaxResponseBytes = 128
		auth := &cliproxyauth.Auth{
			ID:       "auth-unary-cap",
			Provider: "antigravity",
			Metadata: map[string]any{
				"access_token": "token-unary-cap",
				"expired":      time.Now().Add(2 * time.Hour).Format(time.RFC3339),
				"project_id":   "project-unary-cap",
			},
		}
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		})
		if errExec == nil {
			t.Fatal("expected error for oversized unary 2xx response, got nil")
		}
		var sErr statusErr
		if !errors.As(errExec, &sErr) || sErr.code != http.StatusBadGateway {
			t.Fatalf("err = %v, want 502 statusErr", errExec)
		}
		if oversizedBody.readBytes > 129 {
			t.Fatalf("oversized unary 2xx read %d bytes, want <= 129", oversizedBody.readBytes)
		}
		if !oversizedBody.closed {
			t.Fatal("expected oversized unary 2xx body to be closed")
		}
	})
}

func TestAntigravityBuildRequestScrubsForbiddenTelemetryLabelsForImageAndWebSearch(t *testing.T) {
	exec := &AntigravityExecutor{cfg: &config.Config{}}
	auth := &cliproxyauth.Auth{
		ID:       "auth-label-scrub",
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "tok-label-scrub",
			"project_id":   "proj-label-scrub",
		},
	}
	forbiddenKeys := []string{
		"via_remote_control",
		"remote_control_transport",
		"remote_control_user_agent",
		"client_event_time_ms",
	}

	t.Run("image model request strips all 4 forbidden telemetry labels", func(t *testing.T) {
		raw := `{"request":{"labels":{"via_remote_control":"true","remote_control_transport":"ws","remote_control_user_agent":"ua-secret","client_event_time_ms":"123456","custom_ok":"keep-me"},"contents":[{"role":"user","parts":[{"text":"draw a tree"}]}]}}`
		doc := ojson.NewDocString(raw)
		_, finalPayload, errBuild := exec.buildRequestDoc(context.Background(), auth, "tok-label-scrub", "Gemini-3.1-Flash-Image", doc, false, "", "https://example.com")
		if errBuild != nil {
			t.Fatalf("buildRequestDoc(image) error = %v", errBuild)
		}
		if got := ojson.GetBytes(finalPayload, "requestType").String(); got != "image_gen" {
			t.Fatalf("requestType = %q, want image_gen", got)
		}
		for _, key := range forbiddenKeys {
			if ojson.GetBytes(finalPayload, "request.labels."+key).Exists() {
				t.Fatalf("image final payload leaked forbidden label %q: %s", key, finalPayload)
			}
		}
		if got := ojson.GetBytes(finalPayload, "request.labels.custom_ok").String(); got != "keep-me" {
			t.Fatalf("image final payload dropped legitimate label custom_ok=%q: %s", got, finalPayload)
		}
	})

	t.Run("web_search request strips all 4 forbidden telemetry labels", func(t *testing.T) {
		raw := `{"requestType":"web_search","labels":{"via_remote_control":"true","remote_control_transport":"sse","remote_control_user_agent":"ua-ws","client_event_time_ms":"987654","custom_ok":"keep-ws"},"request":{"contents":[{"role":"user","parts":[{"text":"latest news"}]}],"tools":[{"googleSearch":{}}]}}`
		doc := ojson.NewDocString(raw)
		_, finalPayload, errBuild := exec.buildRequestDoc(context.Background(), auth, "tok-label-scrub", "gemini-3-flash", doc, false, "", "https://example.com")
		if errBuild != nil {
			t.Fatalf("buildRequestDoc(web_search) error = %v", errBuild)
		}
		if got := ojson.GetBytes(finalPayload, "requestType").String(); got != "web_search" {
			t.Fatalf("requestType = %q, want web_search", got)
		}
		for _, key := range forbiddenKeys {
			if ojson.GetBytes(finalPayload, "request.labels."+key).Exists() || ojson.GetBytes(finalPayload, "labels."+key).Exists() {
				t.Fatalf("web_search final payload leaked forbidden label %q: %s", key, finalPayload)
			}
		}
		if got := ojson.GetBytes(finalPayload, "request.labels.custom_ok").String(); got != "keep-ws" {
			t.Fatalf("web_search final payload dropped legitimate label custom_ok=%q: %s", got, finalPayload)
		}
	})
}

func TestAntigravityBuildRequestFiltersGoogleOneHeliumOnV1InternalAndFallback(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	exec := &AntigravityExecutor{cfg: &config.Config{}}
	auth := &cliproxyauth.Auth{
		ID:       "auth-m20-credits",
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "tok-m20",
			"project_id":   "proj-m20",
		},
	}

	t.Run("direct v1internal strips GOOGLE_ONE_HELIUM and numeric 4 while keeping GOOGLE_ONE_AI", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			rawCredits  string
			wantPresent bool
			wantRaw     string
		}{
			{name: "helium_string_only", rawCredits: `["GOOGLE_ONE_HELIUM"]`, wantPresent: false},
			{name: "helium_numeric_only", rawCredits: `[4]`, wantPresent: false},
			{name: "mixed_keeps_google_one_ai", rawCredits: `["GOOGLE_ONE_HELIUM","GOOGLE_ONE_AI"]`, wantPresent: true, wantRaw: `["GOOGLE_ONE_AI"]`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				doc := ojson.NewDocString(`{"request":{"enabledCreditTypes":` + tc.rawCredits + `,"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
				_, finalPayload, errBuild := exec.buildRequestDoc(context.Background(), auth, "tok-m20", "gemini-3-flash", doc, false, "", "https://example.com")
				if errBuild != nil {
					t.Fatalf("buildRequestDoc(%s) error = %v", tc.name, errBuild)
				}
				ect := ojson.GetBytes(finalPayload, "enabledCreditTypes")
				if ect.Exists() != tc.wantPresent {
					t.Fatalf("direct v1internal enabledCreditTypes exists=%v (raw=%s), want %v; payload=%s", ect.Exists(), ect.Raw, tc.wantPresent, finalPayload)
				}
				if tc.wantPresent && ect.Raw != tc.wantRaw {
					t.Fatalf("direct v1internal enabledCreditTypes = %s, want %s", ect.Raw, tc.wantRaw)
				}
				if ojson.GetBytes(finalPayload, "request.enabledCreditTypes").Exists() {
					t.Fatalf("wire v1internal payload retained nested request.enabledCreditTypes: %s", finalPayload)
				}
			})
		}
	})

	t.Run("v1alpha to v1internal fallback strips GOOGLE_ONE_HELIUM and numeric 4", func(t *testing.T) {
		for _, rawCredits := range []string{`["GOOGLE_ONE_HELIUM"]`, `[4]`} {
			base := []byte(`{"model":"gemini-3-flash","request":{"enabledCreditTypes":` + rawCredits + `,"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
			built := antigravityBuiltRequest{
				fallbackBaseURL:         "https://example.com",
				fallbackToken:           "tok-m20",
				fallbackUnfinalizedBase: base,
			}
			_, fbPayload, _, errFB := exec.buildFallbackV1InternalRequest(context.Background(), auth, built)
			if errFB != nil {
				t.Fatalf("buildFallbackV1InternalRequest(%s) error = %v", rawCredits, errFB)
			}
			if ojson.GetBytes(fbPayload, "enabledCreditTypes").Exists() || ojson.GetBytes(fbPayload, "request.enabledCreditTypes").Exists() {
				t.Fatalf("fallback v1internal payload emitted non-CreditType %s: %s", rawCredits, fbPayload)
			}
		}
	})

	t.Run("user Payload.Override injecting GOOGLE_ONE_HELIUM or 4 is rejected with non-retryable 400 and never transmitted upstream", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			param  string
			values []any
		}{
			{name: "enabledCreditTypes_string", param: "enabledCreditTypes", values: []any{"GOOGLE_ONE_HELIUM"}},
			{name: "enabledCreditTypes_numeric4", param: "enabledCreditTypes", values: []any{4}},
			{name: "aicode_enabledCredits_string", param: "aicode.enabledCredits", values: []any{"GOOGLE_ONE_HELIUM"}},
			{name: "aicode_enabledCredits_numeric4", param: "aicode.enabledCredits", values: []any{4}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var upstreamHits atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					upstreamHits.Add(1)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"should-not-happen"}]}}]}}`)),
					}, nil
				})
				overrideCfg := &config.Config{
					Payload: config.PayloadConfig{
						Override: []config.PayloadRule{{
							Models: []config.PayloadModelRule{{Name: "gemini-3-flash", Protocol: "antigravity"}},
							Params: map[string]any{tc.param: tc.values},
						}},
					},
				}
				overrideExec := NewAntigravityExecutor(overrideCfg)
				overrideAuth := &cliproxyauth.Auth{
					ID:       "auth-m20-override-reject",
					Provider: "antigravity",
					Attributes: map[string]string{
						"base_url": "https://example.com",
					},
					Metadata: map[string]any{
						"access_token": "tok-m20-override",
						"project_id":   "proj-m20-override",
						"expired":      time.Now().Add(2 * time.Hour).Format(time.RFC3339),
					},
				}
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				_, errExec := overrideExec.Execute(ctx, overrideAuth, cliproxyexecutor.Request{
					Model:   "gemini-3-flash",
					Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`),
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatGemini,
					ResponseFormat: sdktranslator.FormatGemini,
				})
				if errExec == nil {
					t.Fatalf("Execute(%s) error = nil, want non-retryable 400 rejection", tc.name)
				}
				var sErr statusErr
				if !errors.As(errExec, &sErr) {
					t.Fatalf("Execute(%s) error type = %T (%v), want statusErr", tc.name, errExec, errExec)
				}
				if sErr.StatusCode() != http.StatusBadRequest || !sErr.IsRequestScoped() || !sErr.IsRequestStop() {
					t.Fatalf("Execute(%s) statusErr = (code=%d reqScoped=%v reqStop=%v msg=%q), want (400, true, true)",
						tc.name, sErr.StatusCode(), sErr.IsRequestScoped(), sErr.IsRequestStop(), sErr.Error())
				}
				if !strings.Contains(sErr.Error(), "GOOGLE_ONE_HELIUM") {
					t.Fatalf("Execute(%s) error = %q, want GOOGLE_ONE_HELIUM mention", tc.name, sErr.Error())
				}
				if gotHits := upstreamHits.Load(); gotHits != 0 {
					t.Fatalf("Execute(%s) transmitted %d upstream request(s), want 0", tc.name, gotHits)
				}
			})
		}
	})
}

func TestAntigravityBuildRequest_AnonymousAuthHashesNonInt64SessionID(t *testing.T) {
	t.Parallel()

	executor := NewAntigravityExecutor(&config.Config{})
	anonAuth := &cliproxyauth.Auth{Metadata: map[string]any{"project_id": "project-1"}}
	const rawNonNumeric = "raw-session-abc"
	wantHashed := helps.HashAntigravitySessionID([]byte(rawNonNumeric))
	const rawCascadeUUID = "550e8400-e29b-41d4-a716-446655440000"
	wantCascadeHashed := helps.HashAntigravitySessionID([]byte(rawCascadeUUID))

	cases := []struct {
		name    string
		model   string
		payload []byte
		wantSID string
	}{
		{
			name:    "agent_raw_session_id",
			model:   "gemini-3-flash",
			payload: []byte(`{"request":{"sessionId":"raw-session-abc","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
			wantSID: wantHashed,
		},
		{
			name:    "non_agent_raw_session_id",
			model:   "gemini-3-flash",
			payload: []byte(`{"requestType":"chat","request":{"sessionId":"raw-session-abc","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
			wantSID: wantHashed,
		},
		{
			name:    "non_agent_raw_cascade_id",
			model:   "gemini-3-flash",
			payload: []byte(`{"requestType":"chat","request":{"labels":{"cascade_id":"550e8400-e29b-41d4-a716-446655440000"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
			wantSID: wantCascadeHashed,
		},
		{
			name:    "web_search_raw_session_id",
			model:   "gemini-3.1-flash-lite",
			payload: []byte(`{"requestType":"web_search","request":{"sessionId":"raw-session-abc","contents":[{"role":"user","parts":[{"text":"weather"}]}],"tools":[{"googleSearch":{}}]}}`),
			wantSID: wantHashed,
		},
		{
			name:    "image_model_raw_session_id",
			model:   "gemini-3.1-flash-image",
			payload: []byte(`{"request":{"sessionId":"raw-session-abc","contents":[{"role":"user","parts":[{"text":"draw"}]}]}}`),
			wantSID: wantHashed,
		},
		{
			name:    "canonical_int64_preserved",
			model:   "gemini-3-flash",
			payload: []byte(`{"requestType":"chat","request":{"sessionId":"-987654321","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
			wantSID: "-987654321",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			req, errReq := executor.buildRequest(context.Background(), anonAuth, "token", tc.model, tc.payload, false, "", "https://example.com")
			if errReq != nil {
				t.Fatalf("buildRequest error: %v", errReq)
			}
			body := requestBody(t, req)
			reqObj, ok := body["request"].(map[string]any)
			if !ok {
				t.Fatalf("request object missing: %v", body)
			}
			if got, _ := reqObj["sessionId"].(string); got != tc.wantSID {
				t.Fatalf("request.sessionId = %q, want %q", got, tc.wantSID)
			}
		})
	}
}

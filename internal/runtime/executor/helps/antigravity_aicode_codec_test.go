package helps

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestAICodeFlatRequestAndResponseDocRoundTrip(t *testing.T) {
	baseV1Internal := []byte(`{
		"project": "cogent-snow-4mnnp",
		"requestId": "agent-req-1",
		"userPromptId": "prompt-1",
		"userAgent": "antigravity",
		"requestType": "agent",
		"model": "gemini-4-carbon-high",
		"request": {
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"systemInstruction": {"role": "user", "parts": [{"text": "be concise"}]},
			"tools": [{"functionDeclarations": [{"name": "ping"}]}],
			"toolConfig": {"functionCallingConfig": {"mode": "AUTO"}},
			"labels": {
				"cascade_id": "CAS-123",
				"prompt_id": "PROMPT-9",
				"request_id": "REQ-9",
				"trajectory_id": "TRAJ-9",
				"used_claude": "TRUE"
			},
			"safetySettings": [{"category": "HARM_CATEGORY_HARASSMENT", "threshold": "BLOCK_NONE"}],
			"generationConfig": {
				"temperature": 0.2,
				"thinkingConfig": {
					"includeThoughts": true,
					"thinkingLevel": "HIGH",
					"thinkingBudget": 4096
				}
			},
			"sessionId": "-123456789",
			"continuationToken": "cont-tok-1"
		}
	}`)

	t.Run("model arm hoists request fields omits legacy keys and scrubs thinkingBudget", func(t *testing.T) {
		inDoc := ojson.NewDoc(baseV1Internal)
		CanonicalizeAntigravityAICodeRequestDoc(inDoc)
		flatDoc, extraHeaders, errFrame := ToAICodeGenerateContentDoc(inDoc, "", "pro-tier", false)
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDoc error: %v", errFrame)
		}
		if len(extraHeaders) != 0 {
			t.Fatalf("extraHeaders = %v, want empty for non-business mode", extraHeaders)
		}

		// Legacy envelope keys must be omitted.
		for _, omitted := range []string{"project", "requestId", "userPromptId", "userAgent", "requestType", "request", "enabledCreditTypes"} {
			if flatDoc.Get(omitted).Exists() {
				t.Fatalf("flat doc unexpectedly retained legacy key %q: %s", omitted, flatDoc.String())
			}
		}

		// oneof inference: model arm only.
		if got := flatDoc.Get("model").String(); got != "gemini-4-carbon-high" {
			t.Fatalf("model = %q, want gemini-4-carbon-high", got)
		}
		if flatDoc.Get("aicode").Exists() {
			t.Fatalf("flat doc must NOT emit both model and aicode: %s", flatDoc.String())
		}

		// Hoisted fields (continuationToken is unsupported on v1alpha and MUST be omitted).
		for _, hoisted := range []string{"contents", "systemInstruction", "tools", "toolConfig", "labels", "safetySettings", "generationConfig", "sessionId"} {
			if !flatDoc.Get(hoisted).Exists() {
				t.Fatalf("flat doc missing hoisted top-level key %q: %s", hoisted, flatDoc.String())
			}
		}
		if got := flatDoc.Get("sessionId").String(); got != "-123456789" {
			t.Fatalf("sessionId = %q, want -123456789", got)
		}
		if flatDoc.Get("continuationToken").Exists() {
			t.Fatalf("continuationToken must be omitted in v1alpha payload: %s", flatDoc.String())
		}

		// ThinkingConfig mutual exclusion: thinkingLevel active -> delete thinkingBudget.
		if got := flatDoc.Get("generationConfig.thinkingConfig.thinkingLevel").String(); got != "HIGH" {
			t.Fatalf("thinkingLevel = %q, want HIGH", got)
		}
		if flatDoc.Get("generationConfig.thinkingConfig.thinkingBudget").Exists() {
			t.Fatalf("thinkingBudget must be deleted when thinkingLevel is active: %s", flatDoc.String())
		}

		// Entitlement userTier.
		if got := flatDoc.Get("entitlement.userTier").String(); got != "pro-tier" {
			t.Fatalf("entitlement.userTier = %q, want pro-tier", got)
		}

		// Input doc must not be mutated.
		if !inDoc.Get("project").Exists() || !inDoc.Get("request.contents").Exists() {
			t.Fatalf("input v1internal doc was mutated: %s", inDoc.String())
		}
	})

	t.Run("aicode experience + credits arm omits model and preserves valid non-paid credits alongside GOOGLE_ONE_AI", func(t *testing.T) {
		inDoc := ojson.NewDoc(baseV1Internal)
		_ = inDoc.SetRawBytes("enabledCreditTypes", []byte(`["OTHER_CREDIT","GOOGLE_ONE_AI"]`))
		_ = inDoc.Set("request.generationConfig.thinkingConfig.thinkingLevel", "THINKING_LEVEL_UNSPECIFIED")

		CanonicalizeAntigravityAICodeRequestDoc(inDoc)
		flatDoc, _, errFrame := ToAICodeGenerateContentDoc(inDoc, "chat-gemini-3.1-pro-low", "", false)
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDoc error: %v", errFrame)
		}

		// oneof inference: aicode arm only, NEVER model.
		if flatDoc.Get("model").Exists() {
			t.Fatalf("flat doc must NOT emit top-level model when using aicode arm: %s", flatDoc.String())
		}
		if got := flatDoc.Get("aicode.experience").String(); got != "chat-gemini-3.1-pro-low" {
			t.Fatalf("aicode.experience = %q, want chat-gemini-3.1-pro-low", got)
		}
		credits := flatDoc.Get("aicode.enabledCredits").Array()
		if len(credits) != 2 || credits[0].String() != "OTHER_CREDIT" || credits[1].String() != "GOOGLE_ONE_AI" {
			t.Fatalf(`aicode.enabledCredits = %v, want ["OTHER_CREDIT","GOOGLE_ONE_AI"]`, flatDoc.Get("aicode.enabledCredits").Raw)
		}

		// ThinkingConfig mutual exclusion: unspecified thinkingLevel deleted, thinkingBudget retained.
		if flatDoc.Get("generationConfig.thinkingConfig.thinkingLevel").Exists() {
			t.Fatalf("thinkingLevel=THINKING_LEVEL_UNSPECIFIED must be deleted: %s", flatDoc.String())
		}
		if got := flatDoc.Get("generationConfig.thinkingConfig.thinkingBudget").Int(); got != 4096 {
			t.Fatalf("thinkingBudget = %d, want 4096", got)
		}
		if flatDoc.Get("entitlement").Exists() {
			t.Fatalf("entitlement must be omitted when userTier is empty: %s", flatDoc.String())
		}
	})

	t.Run("credits enabled with empty experience uses fallback experience and omits model", func(t *testing.T) {
		inDoc := ojson.NewDoc(baseV1Internal)
		_ = inDoc.SetRawBytes("enabledCreditTypes", []byte(`["GOOGLE_ONE_AI"]`))

		CanonicalizeAntigravityAICodeRequestDoc(inDoc)
		flatDoc, _, errFrame := ToAICodeGenerateContentDoc(inDoc, "", "", false)
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDoc error: %v", errFrame)
		}
		if flatDoc.Get("model").Exists() {
			t.Fatalf("flat doc must NOT emit model when credit fallback activates aicode arm: %s", flatDoc.String())
		}
		if got := flatDoc.Get("aicode.experience").String(); got != AntigravityAICodeFallbackCreditExperience {
			t.Fatalf("aicode.experience = %q, want %q", got, AntigravityAICodeFallbackCreditExperience)
		}
		credits := flatDoc.Get("aicode.enabledCredits").Array()
		if len(credits) != 1 || credits[0].String() != "GOOGLE_ONE_AI" {
			t.Fatalf("aicode.enabledCredits = %s, want [GOOGLE_ONE_AI]", flatDoc.Get("aicode.enabledCredits").Raw)
		}

		// Existing aicode object with empty experience + GOOGLE_ONE_AI credit also activates fallback.
		inDocExisting := ojson.NewDoc(baseV1Internal)
		_ = inDocExisting.SetRawBytes("aicode", []byte(`{"experience":"","enabledCredits":["GOOGLE_ONE_AI"]}`))
		CanonicalizeAntigravityAICodeRequestDoc(inDocExisting)
		flatDocExisting, _, errFrameExisting := ToAICodeGenerateContentDoc(inDocExisting, "", "", false)
		if errFrameExisting != nil {
			t.Fatalf("ToAICodeGenerateContentDoc(existing) error: %v", errFrameExisting)
		}
		if flatDocExisting.Get("model").Exists() {
			t.Fatalf("flat doc must NOT emit model when existing aicode carries GOOGLE_ONE_AI: %s", flatDocExisting.String())
		}
		if got := flatDocExisting.Get("aicode.experience").String(); got != AntigravityAICodeFallbackCreditExperience {
			t.Fatalf("existing aicode.experience = %q, want %q", got, AntigravityAICodeFallbackCreditExperience)
		}

		// Without GOOGLE_ONE_AI credits, an empty-experience aicode object must NEVER be emitted.
		inDocNoCredit := ojson.NewDoc(baseV1Internal)
		_ = inDocNoCredit.SetRawBytes("aicode", []byte(`{"experience":"","enabledCredits":[]}`))
		CanonicalizeAntigravityAICodeRequestDoc(inDocNoCredit)
		flatNoCredit, _, errNoCredit := ToAICodeGenerateContentDoc(inDocNoCredit, "", "", false)
		if errNoCredit != nil {
			t.Fatalf("ToAICodeGenerateContentDoc(noCredit) error: %v", errNoCredit)
		}
		if flatNoCredit.Get("aicode").Exists() {
			t.Fatalf("flat doc must NOT emit experience-less aicode without credits: %s", flatNoCredit.String())
		}
		if got := flatNoCredit.Get("model").String(); got != "gemini-4-carbon-high" {
			t.Fatalf("model = %q, want gemini-4-carbon-high", got)
		}
	})

	t.Run("businessMode moves IDs from labels to X-Aicode headers lowercases remaining labels and omits sessionId", func(t *testing.T) {
		inDoc := ojson.NewDoc(baseV1Internal)
		CanonicalizeAntigravityAICodeRequestDoc(inDoc)
		flatDoc, extraHeaders, errFrame := ToAICodeGenerateContentDoc(inDoc, "", "", true)
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDoc error: %v", errFrame)
		}

		if flatDoc.Get("sessionId").Exists() {
			t.Fatalf("businessMode must omit sessionId per businessaicode proto: %s", flatDoc.String())
		}
		if flatDoc.Get("continuationToken").Exists() {
			t.Fatalf("businessMode must omit continuationToken: %s", flatDoc.String())
		}

		if got := extraHeaders.Get("X-Aicode-Prompt-Id"); got != "PROMPT-9" {
			t.Fatalf("X-Aicode-Prompt-Id = %q, want PROMPT-9", got)
		}
		if got := extraHeaders.Get("X-Aicode-Request-Id"); got != "REQ-9" {
			t.Fatalf("X-Aicode-Request-Id = %q, want REQ-9", got)
		}
		if got := extraHeaders.Get("X-Aicode-Trajectory-Id"); got != "TRAJ-9" {
			t.Fatalf("X-Aicode-Trajectory-Id = %q, want TRAJ-9", got)
		}
		for _, moved := range []string{"prompt_id", "request_id", "trajectory_id"} {
			if flatDoc.Get("labels." + moved).Exists() {
				t.Fatalf("businessMode must delete %q from labels: %s", moved, flatDoc.Get("labels").Raw)
			}
		}
		if got := flatDoc.Get("labels.cascade_id").String(); got != "cas-123" {
			t.Fatalf("labels.cascade_id = %q, want lowercased cas-123", got)
		}
		if got := flatDoc.Get("labels.used_claude").String(); got != "true" {
			t.Fatalf("labels.used_claude = %q, want lowercased true", got)
		}
	})

	t.Run("FromAICodeGenerateContentPayload wraps flat response and lifts creditUsageMetadata", func(t *testing.T) {
		flatResp := []byte(`{
			"candidates": [{"content": {"role": "model", "parts": [{"text": "world"}]}, "finishReason": "STOP"}],
			"promptFeedback": {"blockReason": "BLOCKED_REASON_UNSPECIFIED"},
			"usageMetadata": {"promptTokenCount": 12, "candidatesTokenCount": 5, "totalTokenCount": 17},
			"modelVersion": "gemini-4-carbon-high",
			"responseId": "resp-42",
			"creditUsageMetadata": {
				"consumedCredits": [{"creditType": "GOOGLE_ONE_AI", "creditAmount": 2}],
				"remainingCredits": [{"creditType": "GOOGLE_ONE_AI", "creditAmount": 98}]
			}
		}`)
		nested := FromAICodeGenerateContentPayload(flatResp)
		if got := ojson.GetBytesNoCopy(nested, "response.candidates.0.content.parts.0.text").String(); got != "world" {
			t.Fatalf("response.candidates text = %q, want world (nested=%s)", got, string(nested))
		}
		if got := ojson.GetBytesNoCopy(nested, "response.usageMetadata.totalTokenCount").Int(); got != 17 {
			t.Fatalf("response.usageMetadata.totalTokenCount = %d, want 17", got)
		}
		if got := ojson.GetBytesNoCopy(nested, "response.modelVersion").String(); got != "gemini-4-carbon-high" {
			t.Fatalf("response.modelVersion = %q, want gemini-4-carbon-high", got)
		}
		if got := ojson.GetBytesNoCopy(nested, "response.responseId").String(); got != "resp-42" {
			t.Fatalf("response.responseId = %q, want resp-42", got)
		}
		if got := ojson.GetBytesNoCopy(nested, "response.promptFeedback.blockReason").String(); got != "BLOCKED_REASON_UNSPECIFIED" {
			t.Fatalf("response.promptFeedback.blockReason = %q", got)
		}
		if got := ojson.GetBytesNoCopy(nested, "consumedCredits.0.creditAmount").Int(); got != 2 {
			t.Fatalf("top-level consumedCredits.0.creditAmount = %d, want 2 (nested=%s)", got, string(nested))
		}
		if got := ojson.GetBytesNoCopy(nested, "remainingCredits.0.creditAmount").Int(); got != 98 {
			t.Fatalf("top-level remainingCredits.0.creditAmount = %d, want 98", got)
		}

		// Error objects must pass through untouched.
		errObj := []byte(`{"error":{"code":403,"message":"denied"}}`)
		if got := string(FromAICodeGenerateContentPayload(errObj)); got != string(errObj) {
			t.Fatalf("error object modified: got %s, want %s", got, string(errObj))
		}
		arrErr := []byte(`[{"error":{"code":403,"message":"denied"}}]`)
		if got := string(FromAICodeGenerateContentPayload(arrErr)); got != string(arrErr) {
			t.Fatalf("array error object modified: got %s, want %s", got, string(arrErr))
		}
		// Already-wrapped v1internal response passes through untouched.
		alreadyNested := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}}`)
		if got := string(FromAICodeGenerateContentPayload(alreadyNested)); got != string(alreadyNested) {
			t.Fatalf("already-wrapped response modified: got %s", got)
		}
	})
}

func TestAICodeFinalizePayloadDocBarrierPreserved(t *testing.T) {
	t.Run("snake_case generationConfig aliases normalized before FinalizePayloadDoc allow topP filtering and user thinkingBudget override", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-4-carbon-high", Protocol: "antigravity"}},
						Params: map[string]any{
							"generationConfig.temperature":                   0.77,
							"generationConfig.thinkingConfig.thinkingBudget": 8192,
						},
					},
				},
				Filter: []config.PayloadFilterRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-4-carbon-high", Protocol: "antigravity"}},
						Params: []string{
							"safetySettings",
							"generationConfig.topP",
							"generationConfig.thinkingConfig.thinkingLevel",
						},
					},
				},
			},
		}

		raw := []byte(`{
			"project": "p1",
			"model": "gemini-4-carbon-high",
			"request": {
				"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
				"safetySettings": [{"category": "HARM_CATEGORY_HARASSMENT", "threshold": "BLOCK_NONE"}],
				"generationConfig": {
					"temperature": 0.1,
					"top_p": 0.9,
					"top_k": 40,
					"max_output_tokens": 1024,
					"candidate_count": 1,
					"stop_sequences": ["END"],
					"response_mime_type": "application/json",
					"response_schema": {"type": "OBJECT"},
					"response_json_schema": {"type": "object"},
					"thinking_config": {
						"include_thoughts": true,
						"thinking_level": "HIGH",
						"thinking_budget": 2048
					}
				}
			}
		}`)
		doc := ojson.NewDoc(raw)
		// Pre-finalization canonicalization normalizes snake_case aliases and scrubs built-in ThinkingConfig.
		CanonicalizeAntigravityAICodeRequestDoc(doc)
		for _, snakeKey := range []string{
			"request.generationConfig.top_p",
			"request.generationConfig.top_k",
			"request.generationConfig.max_output_tokens",
			"request.generationConfig.candidate_count",
			"request.generationConfig.stop_sequences",
			"request.generationConfig.response_mime_type",
			"request.generationConfig.response_schema",
			"request.generationConfig.response_json_schema",
			"request.generationConfig.thinking_config",
		} {
			if doc.Get(snakeKey).Exists() {
				t.Fatalf("snake_case alias %q survived pre-finalization canonicalization: %s", snakeKey, doc.String())
			}
		}
		if doc.Get("request.generationConfig.thinkingConfig.thinkingBudget").Exists() {
			t.Fatalf("built-in thinkingBudget should be scrubbed before FinalizePayloadDoc when thinkingLevel is active: %s", doc.String())
		}

		finalizer := NewPayloadFinalizer(cfg, "antigravity", "gemini-4-carbon-high", "antigravity", "request", raw, cliproxyexecutor.Request{Model: "gemini-4-carbon-high"}, cliproxyexecutor.Options{})
		ctx := WithPayloadFinalizer(context.Background(), finalizer)
		FinalizePayloadDoc(ctx, doc)

		flatDoc, _, errFrame := ToAICodeGenerateContentDoc(doc, "", "", false)
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDoc error: %v", errFrame)
		}

		if got := flatDoc.Get("generationConfig.temperature").Float(); got != 0.77 {
			t.Fatalf("temperature = %v, want user override 0.77", got)
		}
		if flatDoc.Get("safetySettings").Exists() {
			t.Fatalf("filtered safetySettings was restored: %s", flatDoc.String())
		}
		if flatDoc.Get("generationConfig.topP").Exists() || flatDoc.Get("generationConfig.top_p").Exists() {
			t.Fatalf("filtered top_p/topP survived into v1alpha payload: %s", flatDoc.String())
		}
		if got := flatDoc.Get("generationConfig.topK").Int(); got != 40 {
			t.Fatalf("topK = %d, want 40", got)
		}
		if got := flatDoc.Get("generationConfig.maxOutputTokens").Int(); got != 1024 {
			t.Fatalf("maxOutputTokens = %d, want 1024", got)
		}
		if got := flatDoc.Get("generationConfig.candidateCount").Int(); got != 1 {
			t.Fatalf("candidateCount = %d, want 1", got)
		}
		if got := flatDoc.Get("generationConfig.stopSequences.0").String(); got != "END" {
			t.Fatalf("stopSequences.0 = %q, want END", got)
		}
		if got := flatDoc.Get("generationConfig.responseMimeType").String(); got != "application/json" {
			t.Fatalf("responseMimeType = %q, want application/json", got)
		}
		if !flatDoc.Get("generationConfig.responseSchema").IsObject() || !flatDoc.Get("generationConfig.responseJsonSchema").IsObject() {
			t.Fatalf("responseSchema/responseJsonSchema missing: %s", flatDoc.String())
		}
		if flatDoc.Get("generationConfig.thinkingConfig.thinkingLevel").Exists() {
			t.Fatalf("filtered thinkingLevel survived: %s", flatDoc.String())
		}
		if got := flatDoc.Get("generationConfig.thinkingConfig.thinkingBudget").Int(); got != 8192 {
			t.Fatalf("user-configured thinkingBudget = %d, want 8192", got)
		}
		if !flatDoc.Get("generationConfig.thinkingConfig.includeThoughts").Bool() {
			t.Fatalf("includeThoughts lost: %s", flatDoc.String())
		}
	})

	t.Run("user-configured thinkingLevel + thinkingBudget conflict returns clear validation error instead of silently deleting thinkingBudget", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-4-carbon-high", Protocol: "antigravity"}},
						Params: map[string]any{
							"generationConfig.thinkingConfig.thinkingBudget": 4096,
						},
					},
				},
			},
		}
		raw := []byte(`{
			"model": "gemini-4-carbon-high",
			"request": {
				"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
				"generationConfig": {
					"thinkingConfig": {"includeThoughts": true, "thinkingLevel": "HIGH"}
				}
			}
		}`)
		doc := ojson.NewDoc(raw)
		CanonicalizeAntigravityAICodeRequestDoc(doc)
		finalizer := NewPayloadFinalizer(cfg, "antigravity", "gemini-4-carbon-high", "antigravity", "request", raw, cliproxyexecutor.Request{Model: "gemini-4-carbon-high"}, cliproxyexecutor.Options{})
		ctx := WithPayloadFinalizer(context.Background(), finalizer)
		FinalizePayloadDoc(ctx, doc)

		_, _, errFrame := ToAICodeGenerateContentDoc(doc, "", "", false)
		if errFrame == nil {
			t.Fatal("ToAICodeGenerateContentDoc() = nil error for conflicting thinkingLevel + user-set thinkingBudget, want validation error")
		}
		// Ensure input doc was NOT mutated (user-configured thinkingBudget preserved).
		if got := doc.Get("request.generationConfig.thinkingConfig.thinkingBudget").Int(); got != 4096 {
			t.Fatalf("input doc thinkingBudget = %d, want 4096 untouched", got)
		}
	})

	t.Run("post-finalization ToAICodeGenerateContentDoc does not silently re-merge snake_case thinking_config", func(t *testing.T) {
		doc := ojson.NewDocString(`{
			"model": "gemini-4-carbon-high",
			"request": {
				"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
				"generationConfig": {
					"thinking_config": {"thinking_budget": 1024}
				}
			}
		}`)
		flatDoc, _, errFrame := ToAICodeGenerateContentDoc(doc, "", "", false)
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDoc error: %v", errFrame)
		}
		if flatDoc.Get("generationConfig.thinkingConfig").Exists() {
			t.Fatalf("ToAICodeGenerateContentDoc unexpectedly re-merged snake_case thinking_config post-finalization: %s", flatDoc.String())
		}
	})
}

func TestAICodeCanonicalizeBeforeFinalizeDoesNotResurrectFilteredAliases(t *testing.T) {
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{
				{
					Models: []config.PayloadModelRule{{Name: "gemini-4-carbon-high", Protocol: "antigravity"}},
					Params: []string{"tools", "safetySettings"},
				},
			},
		},
	}

	raw := []byte(`{
		"model": "gemini-4-carbon-high",
		"tools": [{"functionDeclarations": [{"name": "top_level_tool"}]}],
		"safety_settings": [{"category": "HARM_CATEGORY_HARASSMENT", "threshold": "BLOCK_NONE"}],
		"request": {
			"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
			"tools": [{"functionDeclarations": [{"name": "nested_tool"}]}],
			"safety_settings": [{"category": "HARM_CATEGORY_HATE_SPEECH", "threshold": "BLOCK_NONE"}]
		}
	}`)
	doc := ojson.NewDoc(raw)
	finalizer := NewPayloadFinalizer(cfg, "antigravity", "gemini-4-carbon-high", "antigravity", "request", raw, cliproxyexecutor.Request{Model: "gemini-4-carbon-high"}, cliproxyexecutor.Options{})
	ctx := WithPayloadFinalizer(context.Background(), finalizer)

	CanonicalizeAntigravityAICodeRequestDoc(doc)
	FinalizePayloadDoc(ctx, doc)
	flatDoc, _, errFrame := ToAICodeGenerateContentDoc(doc, "", "", false)
	if errFrame != nil {
		t.Fatalf("ToAICodeGenerateContentDoc error: %v", errFrame)
	}

	if flatDoc.Get("tools").Exists() {
		t.Fatalf("filtered tools was resurrected from top-level alias: %s", flatDoc.String())
	}
	if flatDoc.Get("safetySettings").Exists() {
		t.Fatalf("filtered safetySettings was resurrected from snake_case alias: %s", flatDoc.String())
	}

	// Direct check: ToAICodeGenerateContentDoc itself must NEVER fall back to
	// top-level or snake_case aliases when canonical request.* is absent.
	directDoc := ojson.NewDocString(`{
		"model": "gemini-4-carbon-high",
		"tools": [{"functionDeclarations": [{"name": "orphan_top_level"}]}],
		"request": {
			"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
			"tool_config": {"function_calling_config": {"mode": "AUTO"}}
		}
	}`)
	directFlat, _, errDirect := ToAICodeGenerateContentDoc(directDoc, "", "", false)
	if errDirect != nil {
		t.Fatalf("ToAICodeGenerateContentDoc(direct) error: %v", errDirect)
	}
	if directFlat.Get("tools").Exists() {
		t.Fatalf("ToAICodeGenerateContentDoc resurrected top-level tools: %s", directFlat.String())
	}
	if directFlat.Get("toolConfig").Exists() {
		t.Fatalf("ToAICodeGenerateContentDoc resurrected snake_case tool_config: %s", directFlat.String())
	}
}

func TestAICodeMixedCamelAndSnakeGenerationAndThinkingConfigExclusivity(t *testing.T) {
	t.Run("mixed generationConfig and generation_config with thinkingConfig and thinking_config", func(t *testing.T) {
		raw := []byte(`{
			"model": "gemini-4-carbon-high",
			"request": {
				"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
				"generationConfig": {
					"temperature": 0.4,
					"thinkingConfig": {
						"thinkingBudget": 4096
					}
				},
				"generation_config": {
					"topP": 0.85,
					"thinking_config": {
						"thinking_level": "HIGH",
						"include_thoughts": true
					}
				}
			}
		}`)
		doc := ojson.NewDoc(raw)
		CanonicalizeAntigravityAICodeRequestDoc(doc)

		if doc.Get("request.generation_config").Exists() {
			t.Fatalf("request.generation_config must be deleted before FinalizePayloadDoc: %s", doc.String())
		}
		if doc.Get("request.generationConfig.thinking_config").Exists() {
			t.Fatalf("request.generationConfig.thinking_config must be deleted before FinalizePayloadDoc: %s", doc.String())
		}

		flatDoc, _, errFrame := ToAICodeGenerateContentDoc(doc, "", "", false)
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDoc error: %v", errFrame)
		}
		if flatDoc.Get("generation_config").Exists() || flatDoc.Get("generationConfig.thinking_config").Exists() {
			t.Fatalf("snake_case generation/thinking containers leaked into v1alpha JSON: %s", flatDoc.String())
		}
		if got := flatDoc.Get("generationConfig.temperature").Float(); got != 0.4 {
			t.Fatalf("temperature = %v, want 0.4", got)
		}
		if got := flatDoc.Get("generationConfig.topP").Float(); got != 0.85 {
			t.Fatalf("topP = %v, want 0.85", got)
		}
		if got := flatDoc.Get("generationConfig.thinkingConfig.thinkingLevel").String(); got != "HIGH" {
			t.Fatalf("thinkingLevel = %q, want HIGH (body=%s)", got, flatDoc.String())
		}
		if !flatDoc.Get("generationConfig.thinkingConfig.includeThoughts").Bool() {
			t.Fatalf("includeThoughts must be preserved as true: %s", flatDoc.String())
		}
		if flatDoc.Get("generationConfig.thinkingConfig.thinkingBudget").Exists() || flatDoc.Get("generationConfig.thinkingConfig.thinking_budget").Exists() {
			t.Fatalf("thinkingBudget must be removed when thinkingLevel is active: %s", flatDoc.String())
		}
	})

	t.Run("coexisting thinkingConfig and thinking_config inside generationConfig", func(t *testing.T) {
		raw := []byte(`{
			"model": "gemini-4-carbon-high",
			"request": {
				"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
				"generationConfig": {
					"thinkingConfig": {
						"thinkingLevel": "LOW"
					},
					"thinking_config": {
						"thinking_budget": 2048,
						"include_thoughts": true
					}
				}
			}
		}`)
		doc := ojson.NewDoc(raw)
		CanonicalizeAntigravityAICodeRequestDoc(doc)
		flatDoc, _, errFrame := ToAICodeGenerateContentDoc(doc, "", "", false)
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDoc error: %v", errFrame)
		}

		if flatDoc.Get("generationConfig.thinking_config").Exists() {
			t.Fatalf("thinking_config must be removed: %s", flatDoc.String())
		}
		if got := flatDoc.Get("generationConfig.thinkingConfig.thinkingLevel").String(); got != "LOW" {
			t.Fatalf("thinkingLevel = %q, want LOW", got)
		}
		if flatDoc.Get("generationConfig.thinkingConfig.thinkingBudget").Exists() || flatDoc.Get("generationConfig.thinkingConfig.thinking_budget").Exists() {
			t.Fatalf("thinkingBudget must be scrubbed: %s", flatDoc.String())
		}
		if !flatDoc.Get("generationConfig.thinkingConfig.includeThoughts").Bool() {
			t.Fatalf("includeThoughts must be preserved: %s", flatDoc.String())
		}
	})
}

func TestToAICodeGenerateContentDocWithOptions(t *testing.T) {
	base := []byte(`{
		"project": "p-legacy",
		"model": "gemini-4-carbon-high",
		"request": {
			"contents": [{"role": "user", "parts": [{"text": "hello"}]}],
			"sessionId": "sess-1"
		}
	}`)

	t.Run("unmapped model without credits keeps model arm even when DefaultExperience is set", func(t *testing.T) {
		doc := ojson.NewDoc(base)
		CanonicalizeAntigravityAICodeRequestDoc(doc)
		flatDoc, _, errFrame := ToAICodeGenerateContentDocWithOptions(doc, AICodeFramingOptions{
			DefaultExperience: "agent-default-exp",
		})
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDocWithOptions error: %v", errFrame)
		}
		if got := flatDoc.Get("model").String(); got != "gemini-4-carbon-high" {
			t.Fatalf("model = %q, want gemini-4-carbon-high", got)
		}
		if flatDoc.Get("aicode").Exists() {
			t.Fatalf("aicode must not be emitted without credits or model experience: %s", flatDoc.String())
		}
	})

	t.Run("credits enabled uses DefaultExperience over fallback constant and omits model", func(t *testing.T) {
		doc := ojson.NewDoc(base)
		_ = doc.SetRawBytes("enabledCreditTypes", []byte(`["GOOGLE_ONE_AI"]`))
		CanonicalizeAntigravityAICodeRequestDoc(doc)
		flatDoc, _, errFrame := ToAICodeGenerateContentDocWithOptions(doc, AICodeFramingOptions{
			DefaultExperience: "surface-agent-default",
		})
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDocWithOptions error: %v", errFrame)
		}
		if flatDoc.Get("model").Exists() {
			t.Fatalf("model must be omitted when aicode arm is emitted: %s", flatDoc.String())
		}
		if got := flatDoc.Get("aicode.experience").String(); got != "surface-agent-default" {
			t.Fatalf("aicode.experience = %q, want surface-agent-default", got)
		}
		credits := flatDoc.Get("aicode.enabledCredits").Array()
		if len(credits) != 1 || credits[0].String() != "GOOGLE_ONE_AI" {
			t.Fatalf("aicode.enabledCredits = %s, want [GOOGLE_ONE_AI]", flatDoc.Get("aicode.enabledCredits").Raw)
		}
	})

	t.Run("businessMode emits top-level parent and consumer mode omits parent", func(t *testing.T) {
		doc := ojson.NewDoc(base)
		CanonicalizeAntigravityAICodeRequestDoc(doc)
		bizFlat, _, errBiz := ToAICodeGenerateContentDocWithOptions(doc, AICodeFramingOptions{
			BusinessMode: true,
			Parent:       "my-biz-proj",
		})
		if errBiz != nil {
			t.Fatalf("business framing error: %v", errBiz)
		}
		if got := bizFlat.Get("parent").String(); got != "projects/my-biz-proj" {
			t.Fatalf("business parent = %q, want projects/my-biz-proj", got)
		}

		// Top-level parent is preserved through CanonicalizeAntigravityAICodeRequestDoc into business output.
		docTopParent := ojson.NewDoc(base)
		_ = docTopParent.Set("parent", "projects/explicit-parent")
		CanonicalizeAntigravityAICodeRequestDoc(docTopParent)
		if docTopParent.Get("parent").Exists() {
			t.Fatalf("top-level parent should fold into request.parent: %s", docTopParent.String())
		}
		if got := docTopParent.Get("request.parent").String(); got != "projects/explicit-parent" {
			t.Fatalf("request.parent = %q, want projects/explicit-parent", got)
		}
		bizExplicit, _, errExplicit := ToAICodeGenerateContentDocWithOptions(docTopParent, AICodeFramingOptions{
			BusinessMode: true,
			Parent:       "projects/default-parent",
		})
		if errExplicit != nil {
			t.Fatalf("business explicit parent error: %v", errExplicit)
		}
		if got := bizExplicit.Get("parent").String(); got != "projects/explicit-parent" {
			t.Fatalf("business parent = %q, want projects/explicit-parent", got)
		}

		// Consumer mode must NEVER emit parent even if provided.
		consumerFlat, _, errConsumer := ToAICodeGenerateContentDocWithOptions(docTopParent, AICodeFramingOptions{
			BusinessMode: false,
			Parent:       "projects/should-not-emit",
		})
		if errConsumer != nil {
			t.Fatalf("consumer framing error: %v", errConsumer)
		}
		if consumerFlat.Get("parent").Exists() {
			t.Fatalf("consumer mode must omit parent: %s", consumerFlat.String())
		}
	})

	t.Run("StageAntigravityAICodeDefaultsDoc respects Payload Filter and Override barrier", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-4-carbon-high", Protocol: "antigravity"}},
						Params: map[string]any{
							"parent":               "projects/override-proj",
							"entitlement.userTier": "override-tier",
						},
					},
				},
				Filter: []config.PayloadFilterRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-4-carbon-high", Protocol: "antigravity"}},
						Params: []string{"aicode"},
					},
				},
			},
		}
		// Filtering aicode while GOOGLE_ONE_AI credits remain active must return
		// an explicit error rather than silently dropping paid credits.
		docErr := ojson.NewDoc(base)
		_ = docErr.SetRawBytes("enabledCreditTypes", []byte(`["GOOGLE_ONE_AI"]`))
		CanonicalizeAntigravityAICodeRequestDoc(docErr)
		stagedErr := StageAntigravityAICodeDefaultsDoc(docErr, AICodeFramingOptions{
			Experience:   "staged-exp",
			UserTier:     "staged-tier",
			BusinessMode: true,
			Parent:       "staged-proj",
		})
		finalizerErr := NewPayloadFinalizer(cfg, "antigravity", "gemini-4-carbon-high", "antigravity", "request", base, cliproxyexecutor.Request{Model: "gemini-4-carbon-high"}, cliproxyexecutor.Options{})
		FinalizePayloadDoc(WithPayloadFinalizer(context.Background(), finalizerErr), docErr)
		if _, _, errFrame := ToAICodeGenerateContentDocWithOptions(docErr, AICodeFramingOptions{
			BusinessMode: true,
			Staged:       &stagedErr,
		}); errFrame == nil || !strings.Contains(errFrame.Error(), "aicode request requires a non-empty experience") {
			t.Fatalf("expected non-empty experience error when aicode filtered with active credits, got: %v", errFrame)
		}

		// When credits are not active (or also filtered), filtering aicode cleanly
		// switches oneof inference to top-level model while preserving overrides.
		doc := ojson.NewDoc(base)
		CanonicalizeAntigravityAICodeRequestDoc(doc)
		staged := StageAntigravityAICodeDefaultsDoc(doc, AICodeFramingOptions{
			Experience:   "staged-exp",
			UserTier:     "staged-tier",
			BusinessMode: true,
			Parent:       "staged-proj",
		})
		finalizer := NewPayloadFinalizer(cfg, "antigravity", "gemini-4-carbon-high", "antigravity", "request", base, cliproxyexecutor.Request{Model: "gemini-4-carbon-high"}, cliproxyexecutor.Options{})
		ctx := WithPayloadFinalizer(context.Background(), finalizer)
		FinalizePayloadDoc(ctx, doc)

		flatDoc, _, errFrame := ToAICodeGenerateContentDocWithOptions(doc, AICodeFramingOptions{
			BusinessMode: true,
			Staged:       &staged,
		})
		if errFrame != nil {
			t.Fatalf("framing error: %v", errFrame)
		}
		if flatDoc.Get("aicode").Exists() {
			t.Fatalf("Payload.Filter removed aicode but framing resurrected it: %s", flatDoc.String())
		}
		if got := flatDoc.Get("model").String(); got != "gemini-4-carbon-high" {
			t.Fatalf("model = %q, want gemini-4-carbon-high after aicode filtered", got)
		}
		if got := flatDoc.Get("parent").String(); got != "projects/override-proj" {
			t.Fatalf("parent = %q, want projects/override-proj", got)
		}
		if got := flatDoc.Get("entitlement.userTier").String(); got != "override-tier" {
			t.Fatalf("entitlement.userTier = %q, want override-tier", got)
		}

		// Filter parent + entitlement must not be resurrected either.
		cfgFilterAll := &config.Config{
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-4-carbon-high", Protocol: "antigravity"}},
						Params: []string{"parent", "entitlement"},
					},
				},
			},
		}
		doc2 := ojson.NewDoc(base)
		CanonicalizeAntigravityAICodeRequestDoc(doc2)
		StageAntigravityAICodeDefaultsDoc(doc2, AICodeFramingOptions{
			UserTier:     "staged-tier",
			BusinessMode: true,
			Parent:       "staged-proj",
		})
		finalizer2 := NewPayloadFinalizer(cfgFilterAll, "antigravity", "gemini-4-carbon-high", "antigravity", "request", base, cliproxyexecutor.Request{Model: "gemini-4-carbon-high"}, cliproxyexecutor.Options{})
		FinalizePayloadDoc(WithPayloadFinalizer(context.Background(), finalizer2), doc2)
		flatDoc2, _, errFrame2 := ToAICodeGenerateContentDocWithOptions(doc2, AICodeFramingOptions{
			BusinessMode:          true,
			DisableCreditFallback: true,
		})
		if errFrame2 != nil {
			t.Fatalf("framing2 error: %v", errFrame2)
		}
		if flatDoc2.Get("parent").Exists() || flatDoc2.Get("entitlement").Exists() {
			t.Fatalf("filtered parent/entitlement resurrected: %s", flatDoc2.String())
		}
	})

	t.Run("StripAntigravityAICodeOnlyFieldsDoc removes v1alpha fields while keeping enabledCreditTypes", func(t *testing.T) {
		doc := ojson.NewDocString(`{
			"model": "gemini-4-carbon-high",
			"parent": "projects/p1",
			"entitlement": {"userTier": "tier-1"},
			"aicode": {"experience": "exp-1"},
			"enabledCreditTypes": ["GOOGLE_ONE_AI"],
			"request": {
				"parent": "projects/p2",
				"entitlement": {"userTier": "tier-2"},
				"aicode": {"experience": "exp-2"},
				"contents": [{"role": "user", "parts": [{"text": "hi"}]}]
			}
		}`)
		StripAntigravityAICodeOnlyFieldsDoc(doc)
		for _, gone := range []string{"parent", "entitlement", "aicode", "request.parent", "request.entitlement", "request.aicode"} {
			if doc.Get(gone).Exists() {
				t.Fatalf("field %q survived StripAntigravityAICodeOnlyFieldsDoc: %s", gone, doc.String())
			}
		}
		if !doc.Get("enabledCreditTypes").IsArray() || !doc.Get("request.contents").IsArray() {
			t.Fatalf("v1internal fields lost: %s", doc.String())
		}
	})

	t.Run("bidirectional Payload Filter and Override control enabledCreditTypes and aicode.enabledCredits", func(t *testing.T) {
		runPipeline := func(t *testing.T, inputJSON string, cfg *config.Config, stageOpts AICodeFramingOptions) (*ojson.Doc, error) {
			t.Helper()
			doc := ojson.NewDocString(inputJSON)
			CanonicalizeAntigravityAICodeRequestDoc(doc)
			staged := StageAntigravityAICodeDefaultsDoc(doc, stageOpts)
			finalizer := NewPayloadFinalizer(cfg, "antigravity", "gemini-unmapped", "antigravity", "request", []byte(inputJSON), cliproxyexecutor.Request{Model: "gemini-unmapped"}, cliproxyexecutor.Options{})
			ctx := WithPayloadFinalizer(context.Background(), finalizer)
			FinalizePayloadDoc(ctx, doc)
			flatDoc, _, errFrame := ToAICodeGenerateContentDocWithOptions(doc, AICodeFramingOptions{
				DefaultExperience: stageOpts.DefaultExperience,
				BusinessMode:      stageOpts.BusinessMode,
				Staged:            &staged,
				AICodeFiltered:    PayloadFiltersPath(ctx, "aicode") || PayloadFiltersPath(ctx, "aicode.experience"),
			})
			return flatDoc, errFrame
		}

		withCredits := `{"model":"gemini-unmapped","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		noCredits := `{"model":"gemini-unmapped","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`

		// 1) Disabling credits on an unmapped model via any of the 4 rules retracts
		// synthesized fallback aicode and cleanly emits top-level model.
		disableCases := []struct {
			name string
			cfg  *config.Config
		}{
			{
				name: "filter enabledCreditTypes",
				cfg: &config.Config{Payload: config.PayloadConfig{Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
					Params: []string{"enabledCreditTypes"},
				}}}},
			},
			{
				name: "override enabledCreditTypes empty",
				cfg: &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
					Params: map[string]any{"enabledCreditTypes": []any{}},
				}}}},
			},
			{
				name: "filter aicode.enabledCredits",
				cfg: &config.Config{Payload: config.PayloadConfig{Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
					Params: []string{"aicode.enabledCredits"},
				}}}},
			},
			{
				name: "override aicode.enabledCredits empty",
				cfg: &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
					Params: map[string]any{"aicode.enabledCredits": []any{}},
				}}}},
			},
		}
		for _, tc := range disableCases {
			t.Run(tc.name, func(t *testing.T) {
				flatDoc, err := runPipeline(t, withCredits, tc.cfg, AICodeFramingOptions{})
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if flatDoc.Get("aicode").Exists() {
					t.Fatalf("expected synthesized aicode retracted when credits disabled: %s", flatDoc.String())
				}
				if got := flatDoc.Get("model").String(); got != "gemini-unmapped" {
					t.Fatalf("model = %q, want gemini-unmapped (body=%s)", got, flatDoc.String())
				}
			})
		}

		// 2) Disabling credits on a mapped model keeps aicode.experience and omits enabledCredits.
		for _, tc := range disableCases {
			t.Run("mapped_"+tc.name, func(t *testing.T) {
				flatDoc, err := runPipeline(t, withCredits, tc.cfg, AICodeFramingOptions{Experience: "mapped-exp"})
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got := flatDoc.Get("aicode.experience").String(); got != "mapped-exp" {
					t.Fatalf("aicode.experience = %q, want mapped-exp", got)
				}
				if flatDoc.Get("aicode.enabledCredits").Exists() {
					t.Fatalf("expected aicode.enabledCredits omitted: %s", flatDoc.String())
				}
				if flatDoc.Get("model").Exists() {
					t.Fatalf("model must be omitted when aicode.experience is active: %s", flatDoc.String())
				}
			})
		}

		// 3) Enabling credits via Payload.Override on an unmapped model triggers
		// DefaultExperience -> AntigravityAICodeFallbackCreditExperience.
		enableCases := []struct {
			name       string
			params     map[string]any
			defaultExp string
			wantExp    string
		}{
			{
				name:       "override enabledCreditTypes triggers fallback",
				params:     map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
				defaultExp: "",
				wantExp:    AntigravityAICodeFallbackCreditExperience,
			},
			{
				name:       "override enabledCreditTypes uses DefaultExperience",
				params:     map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
				defaultExp: "surface-default-exp",
				wantExp:    "surface-default-exp",
			},
			{
				name:       "override aicode.enabledCredits triggers fallback",
				params:     map[string]any{"aicode.enabledCredits": []any{"GOOGLE_ONE_AI"}},
				defaultExp: "",
				wantExp:    AntigravityAICodeFallbackCreditExperience,
			},
		}
		for _, tc := range enableCases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
					Params: tc.params,
				}}}}
				flatDoc, err := runPipeline(t, noCredits, cfg, AICodeFramingOptions{DefaultExperience: tc.defaultExp})
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if flatDoc.Get("model").Exists() {
					t.Fatalf("model must be omitted when credits activate aicode: %s", flatDoc.String())
				}
				if got := flatDoc.Get("aicode.experience").String(); got != tc.wantExp {
					t.Fatalf("aicode.experience = %q, want %q (body=%s)", got, tc.wantExp, flatDoc.String())
				}
				if got := flatDoc.Get("aicode.enabledCredits.0").String(); got != "GOOGLE_ONE_AI" {
					t.Fatalf("aicode.enabledCredits.0 = %q, want GOOGLE_ONE_AI (body=%s)", got, flatDoc.String())
				}
			})
		}
	})

	t.Run("non-empty aicode without experience returns error instead of dropping aicode", func(t *testing.T) {
		// 1) aicode retains files after Payload.Filter strips aicode.experience.
		cfgFilterExp := &config.Config{Payload: config.PayloadConfig{Filter: []config.PayloadFilterRule{{
			Models: []config.PayloadModelRule{{Name: "gemini-4-carbon-high", Protocol: "antigravity"}},
			Params: []string{"aicode.experience"},
		}}}}
		docFiles := ojson.NewDocString(`{"model":"gemini-4-carbon-high","aicode":{"files":[{"path":"a.go"}]},"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		CanonicalizeAntigravityAICodeRequestDoc(docFiles)
		stagedFiles := StageAntigravityAICodeDefaultsDoc(docFiles, AICodeFramingOptions{Experience: "staged-exp"})
		f1 := NewPayloadFinalizer(cfgFilterExp, "antigravity", "gemini-4-carbon-high", "antigravity", "request", docFiles.Bytes(), cliproxyexecutor.Request{Model: "gemini-4-carbon-high"}, cliproxyexecutor.Options{})
		FinalizePayloadDoc(WithPayloadFinalizer(context.Background(), f1), docFiles)
		if _, _, err := ToAICodeGenerateContentDocWithOptions(docFiles, AICodeFramingOptions{Staged: &stagedFiles}); err == nil || !strings.Contains(err.Error(), "aicode request requires a non-empty experience") {
			t.Fatalf("expected non-empty experience error when aicode.files remains, got: %v", err)
		}

		// 2) aicode has additionalContent without experience (direct framing call).
		docAdd := ojson.NewDocString(`{"model":"gemini-4-carbon-high","aicode":{"additionalContent":"ctx"},"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		if _, _, err := ToAICodeGenerateContentDocWithOptions(docAdd, AICodeFramingOptions{}); err == nil || !strings.Contains(err.Error(), "aicode request requires a non-empty experience") {
			t.Fatalf("expected non-empty experience error for aicode.additionalContent without experience, got: %v", err)
		}

		// 3) aicode.experience filtered while aicode.enabledCredits remains active.
		docCredits := ojson.NewDocString(`{"model":"gemini-4-carbon-high","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		CanonicalizeAntigravityAICodeRequestDoc(docCredits)
		stagedCredits := StageAntigravityAICodeDefaultsDoc(docCredits, AICodeFramingOptions{Experience: "staged-exp"})
		f2 := NewPayloadFinalizer(cfgFilterExp, "antigravity", "gemini-4-carbon-high", "antigravity", "request", docCredits.Bytes(), cliproxyexecutor.Request{Model: "gemini-4-carbon-high"}, cliproxyexecutor.Options{})
		FinalizePayloadDoc(WithPayloadFinalizer(context.Background(), f2), docCredits)
		if _, _, err := ToAICodeGenerateContentDocWithOptions(docCredits, AICodeFramingOptions{Staged: &stagedCredits}); err == nil || !strings.Contains(err.Error(), "aicode request requires a non-empty experience") {
			t.Fatalf("expected non-empty experience error when aicode.experience filtered with active credits, got: %v", err)
		}
	})

	t.Run("FrameAntigravityV1InternalDoc strips v1alpha fields without mutating original doc", func(t *testing.T) {
		doc := ojson.NewDocString(`{"model":"gemini-4-carbon-high","parent":"projects/p","entitlement":{"userTier":"t"},"aicode":{"experience":"e"},"request":{"parent":"projects/p2","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		framed := FrameAntigravityV1InternalDoc(doc)
		if framed == doc {
			t.Fatal("expected framed copy when v1alpha fields present")
		}
		for _, gone := range []string{"parent", "entitlement", "aicode", "request.parent", "request.entitlement", "request.aicode"} {
			if framed.Get(gone).Exists() {
				t.Fatalf("framed v1internal doc retained %q: %s", gone, framed.String())
			}
		}
		if !doc.Get("parent").Exists() {
			t.Fatal("FrameAntigravityV1InternalDoc mutated original doc")
		}
		cleanDoc := ojson.NewDocString(`{"model":"gemini-4-carbon-high","request":{"contents":[]}}`)
		if got := FrameAntigravityV1InternalDoc(cleanDoc); got != cleanDoc {
			t.Fatal("expected clean doc to be returned without copying")
		}
	})

	t.Run("StageAntigravityV1InternalCreditsDoc and FrameAntigravityV1InternalDoc honor Payload Filter and Override", func(t *testing.T) {
		runV1Internal := func(t *testing.T, inputJSON string, cfg *config.Config) *ojson.Doc {
			t.Helper()
			doc := ojson.NewDocString(inputJSON)
			StripAntigravityAICodeOnlyFieldsDoc(doc)
			StageAntigravityV1InternalCreditsDoc(doc)
			finalizer := NewPayloadFinalizer(cfg, "antigravity", "gemini-4-carbon-high", "antigravity", "request", []byte(inputJSON), cliproxyexecutor.Request{Model: "gemini-4-carbon-high"}, cliproxyexecutor.Options{})
			ctx := WithPayloadFinalizer(context.Background(), finalizer)
			FinalizePayloadDoc(ctx, doc)
			return FrameAntigravityV1InternalDoc(doc)
		}

		withCredits := `{"model":"gemini-4-carbon-high","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		noCredits := `{"model":"gemini-4-carbon-high","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`

		// Passthrough preserves top-level enabledCreditTypes and omits request.enabledCreditTypes.
		kept := runV1Internal(t, withCredits, &config.Config{})
		if got := kept.Get("enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
			t.Fatalf("kept enabledCreditTypes.0 = %q, want GOOGLE_ONE_AI (doc=%s)", got, kept.String())
		}
		if kept.Get("request.enabledCreditTypes").Exists() {
			t.Fatalf("wire v1internal doc must not retain request.enabledCreditTypes: %s", kept.String())
		}

		// Filter enabledCreditTypes removes both top-level and request.enabledCreditTypes.
		filtered := runV1Internal(t, withCredits, &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-4-carbon-high", Protocol: "antigravity"}},
				Params: []string{"enabledCreditTypes"},
			}},
		}})
		if filtered.Get("enabledCreditTypes").Exists() || filtered.Get("request.enabledCreditTypes").Exists() {
			t.Fatalf("filtered v1internal doc must omit enabledCreditTypes: %s", filtered.String())
		}

		// Override enabledCreditTypes: [] removes both top-level and request.enabledCreditTypes.
		emptied := runV1Internal(t, withCredits, &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-4-carbon-high", Protocol: "antigravity"}},
				Params: map[string]any{"enabledCreditTypes": []any{}},
			}},
		}})
		if emptied.Get("enabledCreditTypes").Exists() || emptied.Get("request.enabledCreditTypes").Exists() {
			t.Fatalf("emptied v1internal doc must omit enabledCreditTypes: %s", emptied.String())
		}

		// Override enabledCreditTypes: ["GOOGLE_ONE_AI"] hoists to top-level enabledCreditTypes.
		enabled := runV1Internal(t, noCredits, &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-4-carbon-high", Protocol: "antigravity"}},
				Params: map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
			}},
		}})
		if got := enabled.Get("enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
			t.Fatalf("enabled enabledCreditTypes.0 = %q, want GOOGLE_ONE_AI (doc=%s)", got, enabled.String())
		}
		if enabled.Get("request.enabledCreditTypes").Exists() {
			t.Fatalf("wire v1internal doc must not retain request.enabledCreditTypes: %s", enabled.String())
		}
	})

	t.Run("PayloadFiltersPath keeps Filter aicode consistent across original and Override enabledCreditTypes", func(t *testing.T) {
		withCredits := `{"model":"gemini-unmapped","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		noCredits := `{"model":"gemini-unmapped","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`

		runCase := func(t *testing.T, inputJSON string, cfg *config.Config) (*ojson.Doc, bool, error) {
			t.Helper()
			doc := ojson.NewDocString(inputJSON)
			CanonicalizeAntigravityAICodeRequestDoc(doc)
			staged := StageAntigravityAICodeDefaultsDoc(doc, AICodeFramingOptions{})
			beforeEvals := PayloadConfigEvaluationCount()
			finalizer := NewPayloadFinalizer(cfg, "antigravity", "gemini-unmapped", "antigravity", "request", []byte(inputJSON), cliproxyexecutor.Request{Model: "gemini-unmapped"}, cliproxyexecutor.Options{})
			ctx := WithPayloadFinalizer(context.Background(), finalizer)
			FinalizePayloadDoc(ctx, doc)
			aicodeFiltered := PayloadFiltersPath(ctx, "aicode") || PayloadFiltersPath(ctx, "aicode.experience")
			if gotDelta := PayloadConfigEvaluationCount() - beforeEvals; gotDelta != 1 {
				t.Fatalf("payload rule evaluations = %d, want exactly 1", gotDelta)
			}
			flatDoc, _, errFrame := ToAICodeGenerateContentDocWithOptions(doc, AICodeFramingOptions{
				Staged:         &staged,
				AICodeFiltered: aicodeFiltered,
			})
			return flatDoc, aicodeFiltered, errFrame
		}

		// 1) Original credits + Filter: ["aicode"] -> explicit rejection error.
		cfgFilterOnly := &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: []string{"aicode"},
			}},
		}}
		_, filteredOrig, errOrig := runCase(t, withCredits, cfgFilterOnly)
		if !filteredOrig || errOrig == nil || !strings.Contains(errOrig.Error(), "aicode request requires a non-empty experience") {
			t.Fatalf("original credits + Filter[aicode] = (filtered=%v, err=%v), want explicit experience error", filteredOrig, errOrig)
		}

		// 2) Override credits + Filter: ["aicode"] -> identical explicit rejection error.
		cfgOverrideAndFilter := &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
			}},
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: []string{"aicode"},
			}},
		}}
		_, filteredOver, errOver := runCase(t, noCredits, cfgOverrideAndFilter)
		if !filteredOver || errOver == nil || errOver.Error() != errOrig.Error() {
			t.Fatalf("override credits + Filter[aicode] = (filtered=%v, err=%v), want identical error %q", filteredOver, errOver, errOrig.Error())
		}

		// 3) Override credits + Filter: ["aicode.experience"] -> identical explicit rejection error.
		cfgOverrideAndFilterExp := &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
			}},
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: []string{"aicode.experience"},
			}},
		}}
		_, filteredExp, errExp := runCase(t, noCredits, cfgOverrideAndFilterExp)
		if !filteredExp || errExp == nil || errExp.Error() != errOrig.Error() {
			t.Fatalf("override credits + Filter[aicode.experience] = (filtered=%v, err=%v), want identical error %q", filteredExp, errExp, errOrig.Error())
		}

		// 4) No credits + Filter: ["aicode"] -> cleanly emits top-level model.
		flatNoCredits, filteredNoCredits, errNoCredits := runCase(t, noCredits, cfgFilterOnly)
		if !filteredNoCredits || errNoCredits != nil {
			t.Fatalf("no credits + Filter[aicode] = (filtered=%v, err=%v), want (true, nil)", filteredNoCredits, errNoCredits)
		}
		if flatNoCredits.Get("aicode").Exists() || flatNoCredits.Get("model").String() != "gemini-unmapped" {
			t.Fatalf("expected top-level model only: %s", flatNoCredits.String())
		}

		// 5) Child filter Filter: ["aicode.files"] does NOT count as filtering aicode or aicode.experience.
		cfgChildFilter := &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
			}},
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: []string{"aicode.files"},
			}},
		}}
		flatChild, filteredChild, errChild := runCase(t, noCredits, cfgChildFilter)
		if filteredChild || errChild != nil {
			t.Fatalf("child filter Filter[aicode.files] = (filtered=%v, err=%v), want (false, nil)", filteredChild, errChild)
		}
		if got := flatChild.Get("aicode.experience").String(); got != AntigravityAICodeFallbackCreditExperience {
			t.Fatalf("child filter aicode.experience = %q, want %q", got, AntigravityAICodeFallbackCreditExperience)
		}

		// 6) Non-matching model Filter: ["aicode"] does NOT trigger AICodeFiltered.
		cfgOtherModelFilter := &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
			}},
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "other-model", Protocol: "antigravity"}},
				Params: []string{"aicode"},
			}},
		}}
		flatOther, filteredOther, errOther := runCase(t, noCredits, cfgOtherModelFilter)
		if filteredOther || errOther != nil {
			t.Fatalf("non-matching model filter = (filtered=%v, err=%v), want (false, nil)", filteredOther, errOther)
		}
		if got := flatOther.Get("aicode.experience").String(); got != AntigravityAICodeFallbackCreditExperience {
			t.Fatalf("non-matching model aicode.experience = %q, want %q", got, AntigravityAICodeFallbackCreditExperience)
		}
	})
}

func TestCrossAliasCreditsFilterAndExperienceOverridePreservation(t *testing.T) {
	t.Run("cross-alias Filter disables credits regardless of Override alias", func(t *testing.T) {
		run := func(t *testing.T, model, defaultExp string, cfg *config.Config) *ojson.Doc {
			t.Helper()
			in := `{"model":"` + model + `","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
			doc := ojson.NewDocString(in)
			CanonicalizeAntigravityAICodeRequestDoc(doc)
			staged := StageAntigravityAICodeDefaultsDoc(doc, AICodeFramingOptions{Experience: defaultExp})
			before := PayloadConfigEvaluationCount()
			fin := NewPayloadFinalizer(cfg, "antigravity", model, "antigravity", "request", []byte(in), cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			ctx := WithPayloadFinalizer(context.Background(), fin)
			FinalizePayloadDoc(ctx, doc)
			if gotDelta := PayloadConfigEvaluationCount() - before; gotDelta != 1 {
				t.Fatalf("payload rule evaluations = %d, want 1", gotDelta)
			}
			if !AntigravityPayloadFiltersCredits(ctx) {
				t.Fatal("expected AntigravityPayloadFiltersCredits(ctx) = true")
			}
			flat, _, errFrame := ToAICodeGenerateContentDocWithOptions(doc, AICodeFramingOptions{
				Staged:               &staged,
				AICodeFiltered:       PayloadFiltersPath(ctx, "aicode") || PayloadFiltersPath(ctx, "aicode.experience"),
				CreditsFiltered:      AntigravityPayloadFiltersCredits(ctx),
				ExperienceOverridden: PayloadOverridesPath(ctx, "aicode.experience") || PayloadOverridesPath(ctx, "aicode"),
			})
			if errFrame != nil {
				t.Fatalf("ToAICodeGenerateContentDocWithOptions() error: %v", errFrame)
			}
			return flat
		}

		// Case 1: Override enabledCreditTypes + Filter aicode.enabledCredits
		cfgOverrideECTFilterAICodeEC := &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "*", Protocol: "antigravity"}},
				Params: map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
			}},
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "*", Protocol: "antigravity"}},
				Params: []string{"aicode.enabledCredits"},
			}},
		}}
		mapped1 := run(t, "gemini-2.5-pro", "antigravity", cfgOverrideECTFilterAICodeEC)
		if mapped1.Get("aicode.enabledCredits").Exists() || mapped1.Get("enabledCreditTypes").Exists() {
			t.Fatalf("mapped Override[enabledCreditTypes]+Filter[aicode.enabledCredits] leaked credits: %s", mapped1.String())
		}
		if mapped1.Get("aicode.experience").String() != "antigravity" {
			t.Fatalf("mapped experience = %q, want antigravity: %s", mapped1.Get("aicode.experience").String(), mapped1.String())
		}
		unmapped1 := run(t, "gemini-unmapped", "", cfgOverrideECTFilterAICodeEC)
		if unmapped1.Get("aicode").Exists() || unmapped1.Get("enabledCreditTypes").Exists() || unmapped1.Get("model").String() != "gemini-unmapped" {
			t.Fatalf("unmapped Override[enabledCreditTypes]+Filter[aicode.enabledCredits] want model only: %s", unmapped1.String())
		}

		// Case 2: Override aicode.enabledCredits + Filter enabledCreditTypes
		cfgOverrideAICodeECFilterECT := &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "*", Protocol: "antigravity"}},
				Params: map[string]any{"aicode.enabledCredits": []any{"GOOGLE_ONE_AI"}},
			}},
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "*", Protocol: "antigravity"}},
				Params: []string{"enabledCreditTypes"},
			}},
		}}
		mapped2 := run(t, "gemini-2.5-pro", "antigravity", cfgOverrideAICodeECFilterECT)
		if mapped2.Get("aicode.enabledCredits").Exists() || mapped2.Get("enabledCreditTypes").Exists() {
			t.Fatalf("mapped Override[aicode.enabledCredits]+Filter[enabledCreditTypes] leaked credits: %s", mapped2.String())
		}
		if mapped2.Get("aicode.experience").String() != "antigravity" {
			t.Fatalf("mapped experience = %q, want antigravity: %s", mapped2.Get("aicode.experience").String(), mapped2.String())
		}
		unmapped2 := run(t, "gemini-unmapped", "", cfgOverrideAICodeECFilterECT)
		if unmapped2.Get("aicode").Exists() || unmapped2.Get("enabledCreditTypes").Exists() || unmapped2.Get("model").String() != "gemini-unmapped" {
			t.Fatalf("unmapped Override[aicode.enabledCredits]+Filter[enabledCreditTypes] want model only: %s", unmapped2.String())
		}

		// Verify Filter: ["aicode"] alone does NOT trigger AntigravityPayloadFiltersCredits.
		cfgFilterAICodeOnly := &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: []string{"aicode"},
			}},
		}}
		docOnly := ojson.NewDocString(`{"model":"gemini-unmapped","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		finOnly := NewPayloadFinalizer(cfgFilterAICodeOnly, "antigravity", "gemini-unmapped", "antigravity", "request", docOnly.Bytes(), cliproxyexecutor.Request{Model: "gemini-unmapped"}, cliproxyexecutor.Options{})
		ctxOnly := WithPayloadFinalizer(context.Background(), finOnly)
		FinalizePayloadDoc(ctxOnly, docOnly)
		if AntigravityPayloadFiltersCredits(ctxOnly) {
			t.Fatal("Filter:[aicode] alone must NOT trigger AntigravityPayloadFiltersCredits")
		}
	})

	t.Run("FrameAntigravityV1InternalDocForContext honors dual-alias credit Filter and Override", func(t *testing.T) {
		runV1InternalCtx := func(t *testing.T, inputJSON string, cfg *config.Config) *ojson.Doc {
			t.Helper()
			doc := ojson.NewDocString(inputJSON)
			StripAntigravityAICodeOnlyFieldsDoc(doc)
			staged := StageAntigravityV1InternalCreditsDoc(doc)
			fin := NewPayloadFinalizer(cfg, "antigravity", "gemini-unmapped", "antigravity", "request", []byte(inputJSON), cliproxyexecutor.Request{Model: "gemini-unmapped"}, cliproxyexecutor.Options{})
			ctx := WithPayloadFinalizer(context.Background(), fin)
			FinalizePayloadDoc(ctx, doc)
			beforeFrame := doc.String()
			framed := FrameAntigravityV1InternalDocForContext(ctx, doc, staged)
			if doc.String() != beforeFrame {
				t.Fatalf("FrameAntigravityV1InternalDocForContext mutated input doc: got %s, want %s", doc.String(), beforeFrame)
			}
			for _, forbidden := range []string{"aicode", "request.aicode", "request.enabledCreditTypes", "request.enabled_credit_types", "enabled_credit_types"} {
				if framed.Get(forbidden).Exists() {
					t.Fatalf("framed v1internal doc leaked %q: %s", forbidden, framed.String())
				}
			}
			return framed
		}

		withCredits := `{"project":"p","model":"gemini-unmapped","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		withTwoCredits := `{"project":"p","model":"gemini-unmapped","enabledCreditTypes":["OTHER","GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		noCredits := `{"project":"p","model":"gemini-unmapped","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`

		// 1) Filter: ["aicode.enabledCredits"] suppresses credits.
		framedFilter := runV1InternalCtx(t, withCredits, &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: []string{"aicode.enabledCredits"},
			}},
		}})
		if framedFilter.Get("enabledCreditTypes").Exists() {
			t.Fatalf("v1internal framed doc leaked enabledCreditTypes under Filter[aicode.enabledCredits]: %s", framedFilter.String())
		}

		// 2) Override: {"aicode.enabledCredits": []} suppresses initial credits.
		framedOverrideEmpty := runV1InternalCtx(t, withCredits, &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: map[string]any{"aicode.enabledCredits": []any{}},
			}},
		}})
		if framedOverrideEmpty.Get("enabledCreditTypes").Exists() {
			t.Fatalf("v1internal framed doc leaked enabledCreditTypes under Override[aicode.enabledCredits=[]]: %s", framedOverrideEmpty.String())
		}

		// 3) Filter: ["aicode.enabledCredits.0"] deletes sole staged credit item and suppresses credits.
		framedFilterIdx0 := runV1InternalCtx(t, withCredits, &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: []string{"aicode.enabledCredits.0"},
			}},
		}})
		if framedFilterIdx0.Get("enabledCreditTypes").Exists() {
			t.Fatalf("v1internal framed doc leaked enabledCreditTypes under Filter[aicode.enabledCredits.0]: %s", framedFilterIdx0.String())
		}

		// 4a) With no rules, 2-item array ["OTHER","GOOGLE_ONE_AI"] is preserved untouched.
		framedTwoCreditsPassthrough := runV1InternalCtx(t, withTwoCredits, &config.Config{})
		if got := framedTwoCreditsPassthrough.Get("enabledCreditTypes").Raw; got != `["OTHER","GOOGLE_ONE_AI"]` {
			t.Fatalf(`v1internal passthrough enabledCreditTypes = %s, want ["OTHER","GOOGLE_ONE_AI"]`, got)
		}

		// 4b) Filter: ["aicode.enabledCredits.0"] on 2-item array ["OTHER","GOOGLE_ONE_AI"]
		// removes index 0 ("OTHER") identically to v1alpha and retains ["GOOGLE_ONE_AI"].
		framedTwoCreditsIdx0 := runV1InternalCtx(t, withTwoCredits, &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: []string{"aicode.enabledCredits.0"},
			}},
		}})
		if got := framedTwoCreditsIdx0.Get("enabledCreditTypes").Raw; got != `["GOOGLE_ONE_AI"]` {
			t.Fatalf(`v1internal enabledCreditTypes after Filter[aicode.enabledCredits.0] on 2-item array = %s, want ["GOOGLE_ONE_AI"]`, got)
		}

		// 4b2) Filter: ["aicode.enabledCredits.1"] on 2-item array removes GOOGLE_ONE_AI while keeping OTHER.
		framedTwoCreditsIdx1 := runV1InternalCtx(t, withTwoCredits, &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: []string{"aicode.enabledCredits.1"},
			}},
		}})
		if got := framedTwoCreditsIdx1.Get("enabledCreditTypes").Raw; got != `["OTHER"]` {
			t.Fatalf(`v1internal enabledCreditTypes after Filter[aicode.enabledCredits.1] on 2-item array = %s, want ["OTHER"]`, got)
		}

		// 4c) Filter: ["enabledCreditTypes.1"] on 2-item array removes GOOGLE_ONE_AI while keeping OTHER.
		framedFilterECTIdx1 := runV1InternalCtx(t, withTwoCredits, &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: []string{"enabledCreditTypes.1"},
			}},
		}})
		if got := framedFilterECTIdx1.Get("enabledCreditTypes").Raw; got != `["OTHER"]` {
			t.Fatalf(`v1internal enabledCreditTypes after Filter[enabledCreditTypes.1] = %s, want ["OTHER"]`, got)
		}

		// 5) Override: {"aicode.enabledCredits": ["GOOGLE_ONE_AI"]} enables credits cleanly when not filtered.
		framedOverrideEnable := runV1InternalCtx(t, noCredits, &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: map[string]any{"aicode.enabledCredits": []any{"GOOGLE_ONE_AI"}},
			}},
		}})
		if got := framedOverrideEnable.Get("enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
			t.Fatalf("v1internal enabledCreditTypes.0 under Override[aicode.enabledCredits=[GOOGLE_ONE_AI]] = %q, want GOOGLE_ONE_AI (doc=%s)", got, framedOverrideEnable.String())
		}

		// 6) Override: {"aicode.enabledCredits": ["GOOGLE_ONE_AI"]} + Filter: ["enabledCreditTypes"] still suppresses credits.
		framedOverrideEnableFiltered := runV1InternalCtx(t, noCredits, &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: map[string]any{"aicode.enabledCredits": []any{"GOOGLE_ONE_AI"}},
			}},
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: []string{"enabledCreditTypes"},
			}},
		}})
		if framedOverrideEnableFiltered.Get("enabledCreditTypes").Exists() {
			t.Fatalf("v1internal framed doc leaked enabledCreditTypes when enabledCreditTypes filtered: %s", framedOverrideEnableFiltered.String())
		}

		// 7) Override: {"aicode.experience": "override-exp"} or Filter: ["aicode"] preserves initial credits.
		framedOverrideExp := runV1InternalCtx(t, withCredits, &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: map[string]any{"aicode.experience": "override-exp"},
			}},
		}})
		if got := framedOverrideExp.Get("enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
			t.Fatalf("v1internal lost enabledCreditTypes under Override[aicode.experience]: %s", framedOverrideExp.String())
		}
		framedFilterAICode := runV1InternalCtx(t, withCredits, &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
				Params: []string{"aicode"},
			}},
		}})
		if got := framedFilterAICode.Get("enabledCreditTypes.0").String(); got != "GOOGLE_ONE_AI" {
			t.Fatalf("v1internal lost enabledCreditTypes under Filter[aicode]: %s", framedFilterAICode.String())
		}

		// 8) Non-canonical snake_case Override: {"aicode.enabled_credits": ["GOOGLE_ONE_AI"]}
		// is ignored identically by both v1internal and v1alpha.
		cfgSnakeEnable := &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "*", Protocol: "antigravity"}},
				Params: map[string]any{"aicode.enabled_credits": []any{"GOOGLE_ONE_AI"}},
			}},
		}}
		framedSnakeEnable := runV1InternalCtx(t, noCredits, cfgSnakeEnable)
		if framedSnakeEnable.Get("enabledCreditTypes").Exists() {
			t.Fatalf("v1internal unexpectedly honored snake_case aicode.enabled_credits override: %s", framedSnakeEnable.String())
		}
		for _, tc := range []struct {
			name      string
			model     string
			stagedExp string
		}{
			{name: "v1alpha_mapped", model: "gemini-2.5-pro", stagedExp: "antigravity"},
			{name: "v1alpha_unmapped", model: "gemini-unmapped", stagedExp: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				in := `{"model":"` + tc.model + `","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
				doc := ojson.NewDocString(in)
				CanonicalizeAntigravityAICodeRequestDoc(doc)
				staged := StageAntigravityAICodeDefaultsDoc(doc, AICodeFramingOptions{Experience: tc.stagedExp})
				fin := NewPayloadFinalizer(cfgSnakeEnable, "antigravity", tc.model, "antigravity", "request", []byte(in), cliproxyexecutor.Request{Model: tc.model}, cliproxyexecutor.Options{})
				ctx := WithPayloadFinalizer(context.Background(), fin)
				FinalizePayloadDoc(ctx, doc)
				flat, _, errFrame := ToAICodeGenerateContentDocWithOptions(doc, AICodeFramingOptions{
					Staged:               &staged,
					AICodeFiltered:       PayloadFiltersPath(ctx, "aicode") || PayloadFiltersPath(ctx, "aicode.experience"),
					CreditsFiltered:      AntigravityPayloadFiltersCredits(ctx),
					ExperienceOverridden: PayloadOverridesPath(ctx, "aicode.experience") || PayloadOverridesPath(ctx, "aicode"),
				})
				if errFrame != nil {
					t.Fatalf("ToAICodeGenerateContentDocWithOptions() error: %v", errFrame)
				}
				if AntigravityAICodeDocHasPaidCredits(flat) || flat.Get("aicode.enabledCredits").Exists() || flat.Get("aicode.enabled_credits").Exists() {
					t.Fatalf("v1alpha unexpectedly emitted paid credits under snake_case aicode.enabled_credits override: %s", flat.String())
				}
			})
		}
	})

	t.Run("explicit Override aicode.experience equal to fallback default is preserved when credits filtered", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cfg  *config.Config
		}{
			{
				name: "Override string equal to fallback default",
				cfg: &config.Config{Payload: config.PayloadConfig{
					Override: []config.PayloadRule{{
						Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
						Params: map[string]any{"aicode.experience": AntigravityAICodeFallbackCreditExperience},
					}},
					Filter: []config.PayloadFilterRule{{
						Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
						Params: []string{"enabledCreditTypes"},
					}},
				}},
			},
			{
				name: "OverrideRaw string equal to fallback default",
				cfg: &config.Config{Payload: config.PayloadConfig{
					OverrideRaw: []config.PayloadRule{{
						Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
						Params: map[string]any{"aicode.experience": `"` + AntigravityAICodeFallbackCreditExperience + `"`},
					}},
					Filter: []config.PayloadFilterRule{{
						Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
						Params: []string{"enabledCreditTypes"},
					}},
				}},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				in := `{"model":"gemini-unmapped","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
				doc := ojson.NewDocString(in)
				CanonicalizeAntigravityAICodeRequestDoc(doc)
				staged := StageAntigravityAICodeDefaultsDoc(doc, AICodeFramingOptions{})
				if !staged.StagedCreditFallback {
					t.Fatalf("expected StagedCreditFallback=true, got %+v", staged)
				}
				before := PayloadConfigEvaluationCount()
				fin := NewPayloadFinalizer(tc.cfg, "antigravity", "gemini-unmapped", "antigravity", "request", []byte(in), cliproxyexecutor.Request{Model: "gemini-unmapped"}, cliproxyexecutor.Options{})
				ctx := WithPayloadFinalizer(context.Background(), fin)
				FinalizePayloadDoc(ctx, doc)
				if gotDelta := PayloadConfigEvaluationCount() - before; gotDelta != 1 {
					t.Fatalf("payload rule evaluations = %d, want 1", gotDelta)
				}
				if !PayloadOverridesPath(ctx, "aicode.experience") {
					t.Fatal("expected PayloadOverridesPath(ctx, aicode.experience) = true")
				}
				flat, _, errFrame := ToAICodeGenerateContentDocWithOptions(doc, AICodeFramingOptions{
					Staged:               &staged,
					AICodeFiltered:       PayloadFiltersPath(ctx, "aicode") || PayloadFiltersPath(ctx, "aicode.experience"),
					CreditsFiltered:      AntigravityPayloadFiltersCredits(ctx),
					ExperienceOverridden: PayloadOverridesPath(ctx, "aicode.experience") || PayloadOverridesPath(ctx, "aicode"),
				})
				if errFrame != nil {
					t.Fatalf("ToAICodeGenerateContentDocWithOptions() error: %v", errFrame)
				}
				if got := flat.Get("aicode.experience").String(); got != AntigravityAICodeFallbackCreditExperience {
					t.Fatalf("aicode.experience = %q, want %q preserved: %s", got, AntigravityAICodeFallbackCreditExperience, flat.String())
				}
				if flat.Get("aicode.enabledCredits").Exists() || flat.Get("enabledCreditTypes").Exists() {
					t.Fatalf("expected credits stripped: %s", flat.String())
				}
				if flat.Get("model").Exists() {
					t.Fatalf("expected no top-level model when explicit aicode.experience preserved: %s", flat.String())
				}
			})
		}
	})

	t.Run("explicit empty aicode.experience override never substitutes default experience", func(t *testing.T) {
		runCase := func(t *testing.T, model, stagedExp, defaultExp, inputJSON string, cfg *config.Config) (*ojson.Doc, error) {
			t.Helper()
			doc := ojson.NewDocString(inputJSON)
			CanonicalizeAntigravityAICodeRequestDoc(doc)
			staged := StageAntigravityAICodeDefaultsDoc(doc, AICodeFramingOptions{
				Experience:        stagedExp,
				DefaultExperience: defaultExp,
			})
			before := PayloadConfigEvaluationCount()
			fin := NewPayloadFinalizer(cfg, "antigravity", model, "antigravity", "request", []byte(inputJSON), cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
			ctx := WithPayloadFinalizer(context.Background(), fin)
			FinalizePayloadDoc(ctx, doc)
			if gotDelta := PayloadConfigEvaluationCount() - before; gotDelta != 1 {
				t.Fatalf("payload rule evaluations = %d, want 1", gotDelta)
			}
			if !PayloadOverridesPath(ctx, "aicode.experience") {
				t.Fatal("expected PayloadOverridesPath(ctx, aicode.experience) = true")
			}
			flat, _, errFrame := ToAICodeGenerateContentDocWithOptions(doc, AICodeFramingOptions{
				DefaultExperience:    defaultExp,
				Staged:               &staged,
				AICodeFiltered:       PayloadFiltersPath(ctx, "aicode") || PayloadFiltersPath(ctx, "aicode.experience"),
				CreditsFiltered:      AntigravityPayloadFiltersCredits(ctx),
				ExperienceOverridden: PayloadOverridesPath(ctx, "aicode.experience") || PayloadOverridesPath(ctx, "aicode"),
			})
			return flat, errFrame
		}

		noCredits := `{"model":"gemini-unmapped","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		withCredits := `{"model":"gemini-2.5-pro","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`

		// 1) Unmapped model + NO initial credits + Override: {"enabledCreditTypes": ["GOOGLE_ONE_AI"], "aicode.experience": ""}
		// MUST reject locally and NEVER substitute DefaultExperience or AntigravityAICodeFallbackCreditExperience.
		for _, tc := range []struct {
			name       string
			defaultExp string
			cfg        *config.Config
		}{
			{
				name: "Override empty string without DefaultExperience",
				cfg: &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
					Params: map[string]any{
						"enabledCreditTypes": []any{"GOOGLE_ONE_AI"},
						"aicode.experience":  "",
					},
				}}}},
			},
			{
				name:       "Override empty string with DefaultExperience",
				defaultExp: "surface-default-exp",
				cfg: &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
					Params: map[string]any{
						"enabledCreditTypes": []any{"GOOGLE_ONE_AI"},
						"aicode.experience":  "",
					},
				}}}},
			},
			{
				name: "OverrideRaw empty string with aicode.enabledCredits",
				cfg: &config.Config{Payload: config.PayloadConfig{
					Override: []config.PayloadRule{{
						Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
						Params: map[string]any{"aicode.enabledCredits": []any{"GOOGLE_ONE_AI"}},
					}},
					OverrideRaw: []config.PayloadRule{{
						Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
						Params: map[string]any{"aicode.experience": `""`},
					}},
				}},
			},
			{
				name: "Override whitespace-only experience with credits",
				cfg: &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-unmapped", Protocol: "antigravity"}},
					Params: map[string]any{
						"enabledCreditTypes": []any{"GOOGLE_ONE_AI"},
						"aicode.experience":  "   ",
					},
				}}}},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				flat, err := runCase(t, "gemini-unmapped", "", tc.defaultExp, noCredits, tc.cfg)
				if err == nil || !strings.Contains(err.Error(), "aicode request requires a non-empty experience") {
					t.Fatalf("got (doc=%v, err=%v), want explicit non-empty experience error", flat, err)
				}
			})
		}

		// 2) Mapped model + WITH initial credits + Override: {"aicode.experience": ""} also rejects.
		cfgEmptyExpOnly := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{
			Models: []config.PayloadModelRule{{Name: "*", Protocol: "antigravity"}},
			Params: map[string]any{"aicode.experience": ""},
		}}}}
		if flat, errRunCase := runCase(t, "gemini-2.5-pro", "antigravity", "", withCredits, cfgEmptyExpOnly); errRunCase == nil || !strings.Contains(errRunCase.Error(), "aicode request requires a non-empty experience") {
			t.Fatalf("mapped with credits + Override[aicode.experience=''] got (doc=%v, err=%v), want explicit error", flat, errRunCase)
		}

		// 3) No credits + Override: {"aicode.experience": ""} cleanly omits aicode and emits model
		// on both unmapped and mapped models.
		for _, tc := range []struct {
			name      string
			model     string
			stagedExp string
			input     string
		}{
			{name: "unmapped_no_credits", model: "gemini-unmapped", stagedExp: "", input: noCredits},
			{name: "mapped_no_credits", model: "gemini-2.5-pro", stagedExp: "antigravity", input: `{"model":"gemini-2.5-pro","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				flat, err := runCase(t, tc.model, tc.stagedExp, "", tc.input, cfgEmptyExpOnly)
				if err != nil {
					t.Fatalf("unexpected error without credits: %v", err)
				}
				if flat.Get("aicode").Exists() {
					t.Fatalf("expected aicode omitted when experience overridden empty without credits: %s", flat.String())
				}
				if got := flat.Get("model").String(); got != tc.model {
					t.Fatalf("model = %q, want %q (doc=%s)", got, tc.model, flat.String())
				}
			})
		}
	})

	t.Run("FrameAntigravityV1InternalCountTokensDoc strips credits and AICode fields without mutating doc", func(t *testing.T) {
		doc := ojson.NewDocString(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"parent":"p","request":{"enabledCreditTypes":["GOOGLE_ONE_AI"],"enabled_credit_types":["GOOGLE_ONE_AI"],"aicode":{"experience":"exp"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		before := doc.String()
		framed := FrameAntigravityV1InternalCountTokensDoc(doc)
		if doc.String() != before {
			t.Fatalf("FrameAntigravityV1InternalCountTokensDoc mutated input doc: got %s, want %s", doc.String(), before)
		}
		for _, forbidden := range []string{"enabledCreditTypes", "enabled_credit_types", "request.enabledCreditTypes", "request.enabled_credit_types", "parent", "aicode", "request.aicode"} {
			if framed.Get(forbidden).Exists() {
				t.Fatalf("CountTokens framed doc leaked %q: %s", forbidden, framed.String())
			}
		}
		if !framed.Get("request.contents").Exists() {
			t.Fatalf("CountTokens framed doc dropped request.contents: %s", framed.String())
		}
	})

	t.Run("AntigravityAICodeDocHasPaidCredits and SuppressAntigravityV1InternalPaidCreditsDoc", func(t *testing.T) {
		if AntigravityAICodeDocHasPaidCredits(nil) {
			t.Fatal("expected false for nil doc")
		}
		if AntigravityAICodeDocHasPaidCredits(ojson.NewDocString(`{"aicode":{"experience":"antigravity"}}`)) {
			t.Fatal("expected false when enabledCredits omitted")
		}
		if !AntigravityAICodeDocHasPaidCredits(ojson.NewDocString(`{"aicode":{"experience":"antigravity","enabledCredits":["GOOGLE_ONE_AI"]}}`)) {
			t.Fatal("expected true when GOOGLE_ONE_AI present")
		}

		// Sole GOOGLE_ONE_AI entry deletes enabledCreditTypes without mutating original doc.
		sole := ojson.NewDocString(`{"project":"p","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"generationConfig":{"temperature":0.2}}}`)
		beforeSole := sole.String()
		suppressedSole := SuppressAntigravityV1InternalPaidCreditsDoc(sole)
		if sole.String() != beforeSole {
			t.Fatalf("SuppressAntigravityV1InternalPaidCreditsDoc mutated input: got %s, want %s", sole.String(), beforeSole)
		}
		if suppressedSole.Get("enabledCreditTypes").Exists() {
			t.Fatalf("expected enabledCreditTypes deleted when only GOOGLE_ONE_AI present: %s", suppressedSole.String())
		}
		if got := suppressedSole.Get("request.generationConfig.temperature").Float(); got != 0.2 {
			t.Fatalf("non-credit field temperature = %v, want 0.2", got)
		}

		// Mixed ["OTHER","GOOGLE_ONE_AI"] removes only GOOGLE_ONE_AI and preserves OTHER.
		mixed := ojson.NewDocString(`{"project":"p","enabledCreditTypes":["OTHER","GOOGLE_ONE_AI"]}`)
		suppressedMixed := SuppressAntigravityV1InternalPaidCreditsDoc(mixed)
		if got := suppressedMixed.Get("enabledCreditTypes").Raw; got != `["OTHER"]` {
			t.Fatalf(`mixed suppressed enabledCreditTypes = %s, want ["OTHER"]`, got)
		}

		// Numeric enum value 1 is also suppressed cleanly.
		numeric := ojson.NewDocString(`{"project":"p","enabledCreditTypes":[1]}`)
		suppressedNumeric := SuppressAntigravityV1InternalPaidCreditsDoc(numeric)
		if suppressedNumeric.Get("enabledCreditTypes").Exists() {
			t.Fatalf("expected numeric GOOGLE_ONE_AI (1) deleted: %s", suppressedNumeric.String())
		}

		// Clean doc without GOOGLE_ONE_AI is returned directly without copying.
		clean := ojson.NewDocString(`{"project":"p","enabledCreditTypes":["OTHER"]}`)
		if got := SuppressAntigravityV1InternalPaidCreditsDoc(clean); got != clean {
			t.Fatal("expected clean doc without GOOGLE_ONE_AI to be returned directly")
		}

		// AntigravityDocHasInitialPaidCredits detects initial GOOGLE_ONE_AI credits
		// consistently across top-level, nested, snake_case, and canonical aicode paths.
		if AntigravityDocHasInitialPaidCredits(nil) {
			t.Fatal("expected false for nil doc")
		}
		if AntigravityDocHasInitialPaidCredits(ojson.NewDocString(`{"project":"p","request":{"contents":[]}}`)) {
			t.Fatal("expected false when no credits present")
		}
		if AntigravityDocHasInitialPaidCredits(ojson.NewDocString(`{"enabledCreditTypes":["OTHER"]}`)) {
			t.Fatal("expected false when only non-GOOGLE_ONE_AI credit present")
		}
		for _, rawDoc := range []string{
			`{"enabledCreditTypes":["GOOGLE_ONE_AI"]}`,
			`{"enabled_credit_types":["GOOGLE_ONE_AI"]}`,
			`{"request":{"enabledCreditTypes":["GOOGLE_ONE_AI"]}}`,
			`{"request":{"enabled_credit_types":[1]}}`,
			`{"request":{"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]}}}`,
			`{"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]}}`,
		} {
			if !AntigravityDocHasInitialPaidCredits(ojson.NewDocString(rawDoc)) {
				t.Fatalf("expected AntigravityDocHasInitialPaidCredits=true for %s", rawDoc)
			}
		}

		// HoistAntigravityAICodeInitialCreditsDoc preserves sole aicode.enabledCredits
		// credit sources before StripAntigravityAICodeOnlyFieldsDoc deletes aicode.
		HoistAntigravityAICodeInitialCreditsDoc(nil)
		for _, rawDoc := range []string{
			`{"project":"p","request":{"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]},"contents":[]}}`,
			`{"project":"p","aicode":{"enabledCredits":["GOOGLE_ONE_AI"]},"request":{"contents":[]}}`,
			`{"project":"p","request":{"aicode":{"enabledCredits":[1]},"contents":[]}}`,
		} {
			doc := ojson.NewDocString(rawDoc)
			HoistAntigravityAICodeInitialCreditsDoc(doc)
			StripAntigravityAICodeOnlyFieldsDoc(doc)
			if !AntigravityDocHasInitialPaidCredits(doc) || doc.Get("enabledCreditTypes.0").String() != "GOOGLE_ONE_AI" {
				t.Fatalf("HoistAntigravityAICodeInitialCreditsDoc failed to preserve credit for %s -> %s", rawDoc, doc.String())
			}
			if doc.Get("aicode").Exists() || doc.Get("request.aicode").Exists() {
				t.Fatalf("aicode survived StripAntigravityAICodeOnlyFieldsDoc: %s", doc.String())
			}
		}

		// Appends GOOGLE_ONE_AI to existing non-paid enabledCreditTypes without duplicating when already present.
		withOther := ojson.NewDocString(`{"enabledCreditTypes":["OTHER"],"request":{"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]}}}`)
		HoistAntigravityAICodeInitialCreditsDoc(withOther)
		StripAntigravityAICodeOnlyFieldsDoc(withOther)
		if got := withOther.Get("enabledCreditTypes").Array(); len(got) != 2 || got[0].String() != "OTHER" || got[1].String() != "GOOGLE_ONE_AI" {
			t.Fatalf("expected [OTHER GOOGLE_ONE_AI], got %s", withOther.String())
		}

		alreadyPaid := ojson.NewDocString(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]}}}`)
		HoistAntigravityAICodeInitialCreditsDoc(alreadyPaid)
		if got := alreadyPaid.Get("enabledCreditTypes").Array(); len(got) != 1 {
			t.Fatalf("expected no duplicate GOOGLE_ONE_AI, got %s", alreadyPaid.String())
		}

		noPaid := ojson.NewDocString(`{"request":{"aicode":{"enabledCredits":["OTHER"]},"contents":[]}}`)
		HoistAntigravityAICodeInitialCreditsDoc(noPaid)
		if got := noPaid.Get("enabledCreditTypes").Raw; got != `["OTHER"]` {
			t.Fatalf(`expected valid non-paid credits hoisted as ["OTHER"], got %s (doc=%s)`, got, noPaid.String())
		}

		// Merges valid non-paid aicode credits onto existing paid enabledCreditTypes.
		paidPlusNonPaid := ojson.NewDocString(`{"enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"aicode":{"enabledCredits":[2,4]}}}`)
		HoistAntigravityAICodeInitialCreditsDoc(paidPlusNonPaid)
		if got := paidPlusNonPaid.Get("enabledCreditTypes").Raw; got != `["GOOGLE_ONE_AI",2]` {
			t.Fatalf(`expected ["GOOGLE_ONE_AI",2] after hoisting non-paid credits, got %s`, got)
		}

		// Non-CreditType GOOGLE_ONE_HELIUM / 4 is never hoisted.
		heliumOnly := ojson.NewDocString(`{"request":{"aicode":{"enabledCredits":[4,"GOOGLE_ONE_HELIUM"]},"contents":[]}}`)
		HoistAntigravityAICodeInitialCreditsDoc(heliumOnly)
		if heliumOnly.Get("enabledCreditTypes").Exists() {
			t.Fatalf("unexpected enabledCreditTypes hoisted for GOOGLE_ONE_HELIUM: %s", heliumOnly.String())
		}

		// Alias precedence between request.aicode and top-level aicode (both camelCase
		// enabledCredits and snake_case enabled_credits) matches
		// CanonicalizeAntigravityAICodeRequestDoc 1:1.
		for _, tc := range []struct {
			name     string
			rawDoc   string
			wantPaid bool
		}{
			{
				name:     "request empty enabledCredits stops before top-level enabledCredits",
				rawDoc:   `{"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]},"request":{"aicode":{"enabledCredits":[]},"contents":[]}}`,
				wantPaid: false,
			},
			{
				name:     "request empty enabledCredits stops before top-level enabled_credits",
				rawDoc:   `{"aicode":{"enabled_credits":["GOOGLE_ONE_AI"]},"request":{"aicode":{"enabledCredits":[]},"contents":[]}}`,
				wantPaid: false,
			},
			{
				name:     "request empty enabled_credits stops before top-level enabled_credits",
				rawDoc:   `{"aicode":{"enabled_credits":["GOOGLE_ONE_AI"]},"request":{"aicode":{"enabled_credits":[]},"contents":[]}}`,
				wantPaid: false,
			},
			{
				name:     "request null enabledCredits shadows top-level enabledCredits",
				rawDoc:   `{"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]},"request":{"aicode":{"enabledCredits":null},"contents":[]}}`,
				wantPaid: false,
			},
			{
				name:     "sole request enabled_credits enables paid credits",
				rawDoc:   `{"request":{"aicode":{"enabled_credits":["GOOGLE_ONE_AI"]},"contents":[]}}`,
				wantPaid: true,
			},
			{
				name:     "sole top-level enabled_credits enables paid credits",
				rawDoc:   `{"aicode":{"enabled_credits":["GOOGLE_ONE_AI"]},"request":{"contents":[]}}`,
				wantPaid: true,
			},
			{
				name:     "request aicode without credit keys merges top-level enabled_credits",
				rawDoc:   `{"aicode":{"enabled_credits":["GOOGLE_ONE_AI"]},"request":{"aicode":{"experience":"exp"},"contents":[]}}`,
				wantPaid: true,
			},
			{
				name:     "request enabled_credits empty still merges missing top-level enabledCredits key",
				rawDoc:   `{"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]},"request":{"aicode":{"enabled_credits":[]},"contents":[]}}`,
				wantPaid: true,
			},
			{
				name:     "top-level empty enabledCredits stops before top-level enabled_credits",
				rawDoc:   `{"aicode":{"enabledCredits":[],"enabled_credits":["GOOGLE_ONE_AI"]},"request":{"contents":[]}}`,
				wantPaid: false,
			},
		} {
			raw := ojson.NewDocString(tc.rawDoc)
			gotBeforeCanon := AntigravityDocHasInitialPaidCredits(raw)
			canon := ojson.NewDocString(tc.rawDoc)
			CanonicalizeAntigravityAICodeRequestDoc(canon)
			gotAfterCanon := AntigravityDocHasInitialPaidCredits(canon)
			if gotBeforeCanon != tc.wantPaid || gotAfterCanon != tc.wantPaid {
				t.Fatalf("%s: beforeCanon=%v afterCanon=%v want=%v (canon=%s)", tc.name, gotBeforeCanon, gotAfterCanon, tc.wantPaid, canon.String())
			}
			HoistAntigravityAICodeInitialCreditsDoc(raw)
			StripAntigravityAICodeOnlyFieldsDoc(raw)
			if hasHoisted := raw.Get("enabledCreditTypes.0").String() == "GOOGLE_ONE_AI"; hasHoisted != tc.wantPaid {
				t.Fatalf("%s: hoisted=%v want=%v (doc=%s)", tc.name, hasHoisted, tc.wantPaid, raw.String())
			}
		}

		// ExtractAntigravityAICodeExperienceDoc extracts trimmed experience from
		// request.aicode.experience or top-level aicode.experience.
		if got := ExtractAntigravityAICodeExperienceDoc(nil); got != "" {
			t.Fatalf("ExtractAntigravityAICodeExperienceDoc(nil) = %q, want empty", got)
		}
		if got := ExtractAntigravityAICodeExperienceDoc(ojson.NewDocString(`{"aicode":{"experience":"  top-exp  "}}`)); got != "top-exp" {
			t.Fatalf("top-level experience = %q, want top-exp", got)
		}
		if got := ExtractAntigravityAICodeExperienceDoc(ojson.NewDocString(`{"aicode":{"experience":"top-exp"},"request":{"aicode":{"experience":"req-exp"}}}`)); got != "req-exp" {
			t.Fatalf("nested experience = %q, want req-exp", got)
		}
	})

	t.Run("v1internal Override enabled_credit_types empty disables staged GOOGLE_ONE_AI and preserves Exist(aicode.experience) parity", func(t *testing.T) {
		runV1InternalWithExp := func(t *testing.T, inputJSON, exp string, cfg *config.Config, standalone bool) *ojson.Doc {
			t.Helper()
			doc := ojson.NewDocString(inputJSON)
			StripAntigravityAICodeOnlyFieldsDoc(doc)
			staged := StageAntigravityV1InternalCreditsDoc(doc, exp)
			fin := NewPayloadFinalizer(cfg, "antigravity", "gemini-2.5-pro", "antigravity", "request", []byte(inputJSON), cliproxyexecutor.Request{Model: "gemini-2.5-pro"}, cliproxyexecutor.Options{})
			ctx := WithPayloadFinalizer(context.Background(), fin)
			FinalizePayloadDoc(ctx, doc)
			var framed *ojson.Doc
			if standalone {
				framed = FrameAntigravityV1InternalDoc(doc)
			} else {
				framed = FrameAntigravityV1InternalDocForContext(ctx, doc, staged)
			}
			for _, forbidden := range []string{"aicode", "request.aicode", "request.enabledCreditTypes", "request.enabled_credit_types", "enabled_credit_types"} {
				if framed.Get(forbidden).Exists() {
					t.Fatalf("framed v1internal doc leaked %q: %s", forbidden, framed.String())
				}
			}
			return framed
		}

		withCredits := `{"project":"p","model":"gemini-2.5-pro","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		noCredits := `{"project":"p","model":"gemini-2.5-pro","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`

		// 1) Override: {"enabled_credit_types": []} disables initial GOOGLE_ONE_AI on both contextual and standalone v1internal framing.
		cfgDisableSnake := &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
				Params: map[string]any{"enabled_credit_types": []any{}},
			}},
		}}
		if framed := runV1InternalWithExp(t, withCredits, "", cfgDisableSnake, false); framed.Get("enabledCreditTypes").Exists() {
			t.Fatalf("v1internal contextual framing leaked enabledCreditTypes under Override[enabled_credit_types=[]]: %s", framed.String())
		}
		if framed := runV1InternalWithExp(t, withCredits, "", cfgDisableSnake, true); framed.Get("enabledCreditTypes").Exists() {
			t.Fatalf("v1internal standalone framing leaked enabledCreditTypes under Override[enabled_credit_types=[]]: %s", framed.String())
		}

		// 1b) v1alpha matches v1internal and disables initial GOOGLE_ONE_AI under Override: {"enabled_credit_types": []}.
		alphaDoc := ojson.NewDocString(withCredits)
		CanonicalizeAntigravityAICodeRequestDoc(alphaDoc)
		stagedAlpha := StageAntigravityAICodeDefaultsDoc(alphaDoc, AICodeFramingOptions{Experience: "antigravity"})
		finAlpha := NewPayloadFinalizer(cfgDisableSnake, "antigravity", "gemini-2.5-pro", "antigravity", "request", []byte(withCredits), cliproxyexecutor.Request{Model: "gemini-2.5-pro"}, cliproxyexecutor.Options{})
		ctxAlpha := WithPayloadFinalizer(context.Background(), finAlpha)
		FinalizePayloadDoc(ctxAlpha, alphaDoc)
		flatAlpha, _, errAlpha := ToAICodeGenerateContentDocWithOptions(alphaDoc, AICodeFramingOptions{
			Staged:               &stagedAlpha,
			AICodeFiltered:       PayloadFiltersPath(ctxAlpha, "aicode") || PayloadFiltersPath(ctxAlpha, "aicode.experience"),
			CreditsFiltered:      AntigravityPayloadFiltersCredits(ctxAlpha),
			ExperienceOverridden: PayloadOverridesPath(ctxAlpha, "aicode.experience") || PayloadOverridesPath(ctxAlpha, "aicode"),
		})
		if errAlpha != nil {
			t.Fatalf("ToAICodeGenerateContentDocWithOptions() error: %v", errAlpha)
		}
		if AntigravityAICodeDocHasPaidCredits(flatAlpha) || flatAlpha.Get("aicode.enabledCredits").Exists() {
			t.Fatalf("v1alpha leaked paid credits under Override[enabled_credit_types=[]]: %s", flatAlpha.String())
		}

		// 2) Exist: ["aicode.experience"] enable direction on v1internal with staged experience.
		cfgExistEnable := &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity", Exist: []string{"aicode.experience"}}},
				Params: map[string]any{"aicode.enabledCredits": []any{"GOOGLE_ONE_AI"}},
			}},
		}}
		if framed := runV1InternalWithExp(t, noCredits, "antigravity", cfgExistEnable, false); framed.Get("enabledCreditTypes.0").String() != "GOOGLE_ONE_AI" {
			t.Fatalf("v1internal failed to enable GOOGLE_ONE_AI under Exist[aicode.experience]: %s", framed.String())
		}
		if framed := runV1InternalWithExp(t, noCredits, "", cfgExistEnable, false); framed.Get("enabledCreditTypes").Exists() {
			t.Fatalf("v1internal unexpectedly matched Exist[aicode.experience] with empty experience: %s", framed.String())
		}

		// 3) Exist: ["aicode.experience"] disable direction on v1internal with staged experience.
		cfgExistDisable := &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity", Exist: []string{"aicode.experience"}}},
				Params: map[string]any{"aicode.enabledCredits": []any{}},
			}},
		}}
		if framed := runV1InternalWithExp(t, withCredits, "antigravity", cfgExistDisable, false); framed.Get("enabledCreditTypes").Exists() {
			t.Fatalf("v1internal failed to disable GOOGLE_ONE_AI under Exist[aicode.experience]: %s", framed.String())
		}
	})
}

func TestAICodeHub2360HardeningCodecAndHelpers(t *testing.T) {
	t.Run("AntigravityAICodeUserTier enforces paidTier hard gate and ignores current_tier", func(t *testing.T) {
		currentOnly := &cliproxyauth.Auth{
			Metadata: map[string]any{"current_tier": "free-tier"},
		}
		if got := AntigravityAICodeUserTier(currentOnly); got != "" {
			t.Fatalf("AntigravityAICodeUserTier(current_tier only) = %q, want empty", got)
		}
		paidAuth := &cliproxyauth.Auth{
			Metadata: map[string]any{"current_tier": "free-tier", "paid_tier": "g1-pro-tier"},
		}
		if got := AntigravityAICodeUserTier(paidAuth); got != "g1-pro-tier" {
			t.Fatalf("AntigravityAICodeUserTier(paid_tier) = %q, want g1-pro-tier", got)
		}
	})

	t.Run("FromAICodeGenerateContentPayload normalizes aicode numeric FinishReason +1 shift", func(t *testing.T) {
		cases := []struct {
			code       int
			wantVertex int64
			wantName   string
		}{
			{code: 0, wantVertex: 0, wantName: "FINISH_REASON_UNSPECIFIED"},
			{code: 1, wantVertex: 1, wantName: "STOP"},
			{code: 2, wantVertex: 2, wantName: "MAX_TOKENS"},
			{code: 3, wantVertex: 3, wantName: "SAFETY"},
			{code: 4, wantVertex: 4, wantName: "RECITATION"},
			{code: 5, wantVertex: 5, wantName: "OTHER"},
			{code: 6, wantVertex: 6, wantName: "BLOCKLIST"},
			{code: 7, wantVertex: 7, wantName: "PROHIBITED_CONTENT"},
			{code: 8, wantVertex: 8, wantName: "SPII"},
			{code: 9, wantVertex: 9, wantName: "MALFORMED_FUNCTION_CALL"},
			// aicode 10..15 shift by +1 to Vertex 11..16 (skipping Vertex 10=MODEL_ARMOR).
			{code: 10, wantVertex: 11, wantName: "IMAGE_SAFETY"},
			{code: 11, wantVertex: 12, wantName: "IMAGE_PROHIBITED_CONTENT"},
			{code: 12, wantVertex: 13, wantName: "IMAGE_RECITATION"},
			{code: 13, wantVertex: 14, wantName: "IMAGE_OTHER"},
			{code: 14, wantVertex: 15, wantName: "UNEXPECTED_TOOL_CALL"},
			{code: 15, wantVertex: 16, wantName: "NO_IMAGE"},
			{code: 16, wantVertex: 0, wantName: "FINISH_REASON_UNSPECIFIED"},
			{code: -1, wantVertex: 0, wantName: "FINISH_REASON_UNSPECIFIED"},
		}
		for _, tc := range cases {
			if gotV := MapAICodeFinishReasonToVertex(int64(tc.code)); gotV != tc.wantVertex {
				t.Fatalf("MapAICodeFinishReasonToVertex(%d) = %d, want %d", tc.code, gotV, tc.wantVertex)
			}
			flat := ojson.NewDocString(`{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]}}]}`)
			_ = flat.Set("candidates.0.finishReason", tc.code)
			out := FromAICodeGenerateContentPayload(flat.Bytes())
			gotRes := ojson.GetBytesNoCopy(out, "response.candidates.0.finishReason")
			if gotRes.Type != ojson.String || gotRes.String() != tc.wantName {
				t.Fatalf("FromAICodeGenerateContentPayload(finishReason=%d) = %s (type=%v), want %q", tc.code, gotRes.Raw, gotRes.Type, tc.wantName)
			}
		}
		// Quoted numeric FinishReason strings are also normalized (+1 shift).
		for _, tc := range []struct {
			raw      string
			wantName string
		}{
			{raw: "10", wantName: "IMAGE_SAFETY"},
			{raw: "11", wantName: "IMAGE_PROHIBITED_CONTENT"},
			{raw: "12", wantName: "IMAGE_RECITATION"},
			{raw: "13", wantName: "IMAGE_OTHER"},
			{raw: "14", wantName: "UNEXPECTED_TOOL_CALL"},
			{raw: "15", wantName: "NO_IMAGE"},
			{raw: "1", wantName: "STOP"},
		} {
			flatQuoted := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"` + tc.raw + `"}]}`)
			outQuoted := FromAICodeGenerateContentPayload(flatQuoted)
			if got := ojson.GetBytesNoCopy(outQuoted, "response.candidates.0.finishReason").String(); got != tc.wantName {
				t.Fatalf("quoted finishReason=%q -> %q, want %q", tc.raw, got, tc.wantName)
			}
		}
		// Formal string FinishReason names pass through unchanged.
		flatStr := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"IMAGE_SAFETY"}]}`)
		outStr := FromAICodeGenerateContentPayload(flatStr)
		if got := ojson.GetBytesNoCopy(outStr, "response.candidates.0.finishReason").String(); got != "IMAGE_SAFETY" {
			t.Fatalf("string finishReason = %q, want IMAGE_SAFETY", got)
		}
	})

	t.Run("NormalizeAntigravityAICodeSafetySettingsDoc maps Vertex 0..4, rejects unrepresentable 5..10, and preserves post-FinalizePayloadDoc overrides", func(t *testing.T) {
		// Exact Vertex 0..10 mapping check.
		vertexCases := []struct {
			code int64
			want string
		}{
			{0, "HARM_CATEGORY_UNSPECIFIED"},
			{1, "HARM_CATEGORY_HATE_SPEECH"},
			{2, "HARM_CATEGORY_DANGEROUS_CONTENT"},
			{3, "HARM_CATEGORY_HARASSMENT"},
			{4, "HARM_CATEGORY_SEXUALLY_EXPLICIT"},
			{5, "HARM_CATEGORY_CIVIC_INTEGRITY"},
			{6, "HARM_CATEGORY_IMAGE_HATE"},
			{7, "HARM_CATEGORY_IMAGE_DANGEROUS_CONTENT"},
			{8, "HARM_CATEGORY_IMAGE_HARASSMENT"},
			{9, "HARM_CATEGORY_IMAGE_SEXUALLY_EXPLICIT"},
			{10, "HARM_CATEGORY_JAILBREAK"},
		}
		for _, tc := range vertexCases {
			got, ok := VertexHarmCategoryEnumName(tc.code)
			if !ok || got != tc.want {
				t.Fatalf("VertexHarmCategoryEnumName(%d) = (%q, %v), want (%q, true)", tc.code, got, ok, tc.want)
			}
		}

		doc := ojson.NewDocString(`{
			"model": "gemini-3-flash",
			"request": {
				"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
				"safetySettings": [
					{"category": 2, "threshold": 4, "method": 1},
					{"category": 3, "threshold": 5, "method": 2},
					{"category": "4", "threshold": "1"},
					{"category": "HARM_CATEGORY_HATE_SPEECH", "threshold": "BLOCK_ONLY_HIGH"}
				]
			}
		}`)
		if errNorm := NormalizeAntigravityAICodeSafetySettingsDoc(doc); errNorm != nil {
			t.Fatalf("NormalizeAntigravityAICodeSafetySettingsDoc() error: %v", errNorm)
		}
		// Simulate a user payload override applied by FinalizePayloadDoc AFTER normalization:
		// ToAICodeGenerateContentDoc must NOT overwrite user-configured values.
		if errSet := doc.Set("request.safetySettings.0.threshold", "USER_OVERRIDE_THRESHOLD"); errSet != nil {
			t.Fatalf("doc.Set override error: %v", errSet)
		}
		flat, _, errConv := ToAICodeGenerateContentDoc(doc, "", "", false)
		if errConv != nil {
			t.Fatalf("ToAICodeGenerateContentDoc() error: %v", errConv)
		}
		if got := flat.Get("safetySettings.0.category").String(); got != "HARM_CATEGORY_DANGEROUS_CONTENT" {
			t.Fatalf("safetySettings[0].category = %q, want HARM_CATEGORY_DANGEROUS_CONTENT", got)
		}
		if got := flat.Get("safetySettings.0.threshold").String(); got != "USER_OVERRIDE_THRESHOLD" {
			t.Fatalf("safetySettings[0].threshold = %q, want USER_OVERRIDE_THRESHOLD preserved after FinalizePayloadDoc", got)
		}
		if got := flat.Get("safetySettings.0.method").String(); got != "SEVERITY" {
			t.Fatalf("safetySettings[0].method = %q, want SEVERITY", got)
		}
		if got := flat.Get("safetySettings.1.category").String(); got != "HARM_CATEGORY_HARASSMENT" {
			t.Fatalf("safetySettings[1].category = %q, want HARM_CATEGORY_HARASSMENT", got)
		}
		if got := flat.Get("safetySettings.1.threshold").String(); got != "OFF" {
			t.Fatalf("safetySettings[1].threshold = %q, want OFF", got)
		}
		if got := flat.Get("safetySettings.1.method").String(); got != "PROBABILITY" {
			t.Fatalf("safetySettings[1].method = %q, want PROBABILITY", got)
		}
		if got := flat.Get("safetySettings.2.category").String(); got != "HARM_CATEGORY_SEXUALLY_EXPLICIT" {
			t.Fatalf("safetySettings[2].category = %q, want HARM_CATEGORY_SEXUALLY_EXPLICIT", got)
		}
		if got := flat.Get("safetySettings.2.threshold").String(); got != "BLOCK_LOW_AND_ABOVE" {
			t.Fatalf("safetySettings[2].threshold = %q, want BLOCK_LOW_AND_ABOVE", got)
		}
		if got := flat.Get("safetySettings.3.category").String(); got != "HARM_CATEGORY_HATE_SPEECH" {
			t.Fatalf("safetySettings[3].category = %q, want HARM_CATEGORY_HATE_SPEECH", got)
		}

		// Vertex 5..10 and unknown categories are unrepresentable in AICode and must error explicitly.
		for _, bad := range []string{
			`{"request":{"safetySettings":[{"category":5}]}}`,
			`{"request":{"safetySettings":[{"category":7}]}}`,
			`{"request":{"safetySettings":[{"category":10}]}}`,
			`{"request":{"safetySettings":[{"category":"HARM_CATEGORY_CIVIC_INTEGRITY"}]}}`,
			`{"request":{"safetySettings":[{"category":"HARM_CATEGORY_JAILBREAK"}]}}`,
			`{"request":{"safetySettings":[{"category":999}]}}`,
			`{"request":{"safetySettings":[{"category":"HARM_CATEGORY_UNKNOWN_XYZ"}]}}`,
		} {
			if errBad := NormalizeAntigravityAICodeSafetySettingsDoc(ojson.NewDocString(bad)); errBad == nil {
				t.Fatalf("NormalizeAntigravityAICodeSafetySettingsDoc(%s) = nil, want explicit error", bad)
			}
		}
	})

	t.Run("businessaicode falls back to top-level requestId when labels.request_id is absent", func(t *testing.T) {
		docNoLabels := ojson.NewDocString(`{
			"model": "gemini-3-flash",
			"requestId": "agent/casc-1/1700000000000/traj-1/0",
			"request": {
				"contents": [{"role": "user", "parts": [{"text": "hi"}]}]
			}
		}`)
		_, hdrs1, err1 := ToAICodeGenerateContentDoc(docNoLabels, "", "", true)
		if err1 != nil {
			t.Fatalf("ToAICodeGenerateContentDoc(no labels) error: %v", err1)
		}
		if got := hdrs1.Get("X-Aicode-Request-Id"); got != "agent/casc-1/1700000000000/traj-1/0" {
			t.Fatalf("X-Aicode-Request-Id (no labels) = %q, want top-level requestId", got)
		}

		docOtherLabels := ojson.NewDocString(`{
			"model": "gemini-3-flash",
			"requestId": "top-level-req-2",
			"request": {
				"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
				"labels": {"prompt_id": "p-2", "CustomKey": "UPPER_VAL"}
			}
		}`)
		flat2, hdrs2, err2 := ToAICodeGenerateContentDoc(docOtherLabels, "", "", true)
		if err2 != nil {
			t.Fatalf("ToAICodeGenerateContentDoc(other labels) error: %v", err2)
		}
		if got := hdrs2.Get("X-Aicode-Request-Id"); got != "top-level-req-2" {
			t.Fatalf("X-Aicode-Request-Id (missing label) = %q, want top-level-req-2", got)
		}
		if got := hdrs2.Get("X-Aicode-Prompt-Id"); got != "p-2" {
			t.Fatalf("X-Aicode-Prompt-Id = %q, want p-2", got)
		}
		if got := flat2.Get("labels.CustomKey").String(); got != "upper_val" {
			t.Fatalf("remaining label lowercased = %q, want upper_val", got)
		}
	})

	t.Run("X-Goog-User-Project omission rules and IsNonAICodeGoogleHost", func(t *testing.T) {
		for _, tc := range []struct {
			rawURL string
			want   bool
		}{
			{rawURL: "https://us-central1.rep.googleapis.com/v1/projects/p", want: true},
			{rawURL: "https://aiplatform.googleapis.com/v1/projects/p", want: true},
			{rawURL: "https://us-central1-aiplatform.googleapis.com/v1", want: true},
			{rawURL: "https://us.aiplatform.googleapis.com.:443/v1", want: true},
			{rawURL: "https://businessaicode.googleapis.com/v1alpha:generateContent", want: true},
			{rawURL: "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent", want: true},
			{rawURL: "https://aicode.googleapis.com/v1alpha:generateContent", want: false},
			{rawURL: "https://aicode.googleapis.com.:443/v1alpha:generateContent", want: false},
			{rawURL: "https://preprod-aicode.sandbox.googleapis.com/v1alpha:fetchConfig", want: false},
			{rawURL: "https://proxy.example.com/v1alpha:generateContent", want: false},
			{rawURL: "https://evil-googleapis.com/v1alpha:generateContent", want: false},
			{rawURL: "https://aiplatform.attacker.example/v1", want: false},
		} {
			if got := antigravity.IsNonAICodeGoogleHost(tc.rawURL); got != tc.want {
				t.Fatalf("IsNonAICodeGoogleHost(%q) = %v, want %v", tc.rawURL, got, tc.want)
			}
		}

		for _, tc := range []struct {
			name      string
			authMode  string
			targetURL string
			wantOmit  bool
		}{
			{name: "paygo_always_omits", authMode: "business_agent_platform_paygo", targetURL: "https://aicode.googleapis.com/v1alpha:generateContent", wantOmit: true},
			{name: "paygo_omits_on_businessaicode", authMode: "business_agent_platform_paygo", targetURL: "https://businessaicode.googleapis.com/v1alpha:generateContent", wantOmit: true},
			{name: "enterprise_omits_on_cloudcode_pa", authMode: "business_licensed_enterprise", targetURL: "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent", wantOmit: true},
			{name: "enterprise_omits_on_consumer_aicode", authMode: "business_licensed_enterprise", targetURL: "https://aicode.googleapis.com/v1alpha:generateContent", wantOmit: true},
			{name: "enterprise_keeps_on_businessaicode", authMode: "business_licensed_enterprise", targetURL: "https://businessaicode.googleapis.com/v1alpha:generateContent", wantOmit: false},
			{name: "personal_omits_on_businessaicode_agreeing_with_IsNonAICodeGoogleHost", authMode: "personal_consumer", targetURL: "https://businessaicode.googleapis.com/v1alpha:generateContent", wantOmit: true},
			{name: "unspecified_omits_on_businessaicode_agreeing_with_IsNonAICodeGoogleHost", authMode: "", targetURL: "https://businessaicode.googleapis.com/v1alpha:generateContent", wantOmit: true},
			{name: "rep_googleapis_omits", authMode: "", targetURL: "https://us-central1.rep.googleapis.com/v1alpha:generateContent", wantOmit: true},
			{name: "aiplatform_omits", authMode: "", targetURL: "https://aiplatform.googleapis.com/v1alpha:generateContent", wantOmit: true},
			{name: "regional_aiplatform_trailing_dot_omits", authMode: "", targetURL: "https://US-CENTRAL1-AIPLATFORM.GOOGLEAPIS.COM.:443/v1", wantOmit: true},
			{name: "cloudcode_pa_omits_for_personal", authMode: "personal_consumer", targetURL: "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent", wantOmit: true},
			{name: "personal_aicode_keeps", authMode: "personal_consumer", targetURL: "https://aicode.googleapis.com/v1alpha:generateContent", wantOmit: false},
			{name: "personal_aicode_trailing_dot_keeps", authMode: "personal_consumer", targetURL: "https://AICODE.GOOGLEAPIS.COM.:443/v1alpha:generateContent", wantOmit: false},
			{name: "custom_proxy_keeps", authMode: "personal_consumer", targetURL: "https://proxy.example.com/v1alpha:generateContent", wantOmit: false},
		} {
			if got := antigravity.ShouldOmitAntigravityUserProjectHeader(tc.authMode, tc.targetURL); got != tc.wantOmit {
				t.Fatalf("ShouldOmitAntigravityUserProjectHeader(%s) = %v, want %v", tc.name, got, tc.wantOmit)
			}
		}
	})

	t.Run("strict 06 §19.3 backend 403 PERMISSION_DENIED and structured-reason precedence", func(t *testing.T) {
		// Valid strict zero-ErrorInfo HTTP 403 PERMISSION_DENIED.
		valid403 := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"route denied"}}`)
		if !IsAntigravityBackendPermissionDenied(http.StatusForbidden, valid403) {
			t.Fatal("expected HTTP 403 zero-ErrorInfo PERMISSION_DENIED to match")
		}
		// Strict 06 §19.3: HTTP 200 in-band frames (statusCode == 0) must NEVER match backend 403 fallback.
		validInBand7 := []byte(`{"error":{"code":7,"status":"PERMISSION_DENIED","message":"route denied"}}`)
		if IsAntigravityBackendPermissionDenied(0, validInBand7) {
			t.Fatal("HTTP 200 in-band code=7 PERMISSION_DENIED must NOT match IsAntigravityBackendPermissionDenied")
		}
		if IsAntigravityBackendPermissionDenied(0, valid403) {
			t.Fatal("HTTP 200 in-band code=403 PERMISSION_DENIED must NOT match IsAntigravityBackendPermissionDenied")
		}
		if IsAntigravityBackendPermissionDenied(http.StatusOK, valid403) {
			t.Fatal("wire HTTP 200 PERMISSION_DENIED must NOT match IsAntigravityBackendPermissionDenied")
		}
		// Strict exact string match on error.status (no TrimSpace or EqualFold).
		for _, bad := range []string{
			`{"error":{"code":403,"status":"permission_denied","message":"lowercase"}}`,
			`{"error":{"code":403,"status":" PERMISSION_DENIED ","message":"padded"}}`,
			`{"error":{"code":403,"status":7,"message":"numeric status"}}`,
			`{"error":"PERMISSION_DENIED"}`,
		} {
			if IsAntigravityBackendPermissionDenied(http.StatusForbidden, []byte(bad)) {
				t.Fatalf("non-exact status %s must NOT match IsAntigravityBackendPermissionDenied", bad)
			}
		}
		// Must REJECT non-403 HTTP status even if inner body says PERMISSION_DENIED.
		if IsAntigravityBackendPermissionDenied(http.StatusBadRequest, valid403) {
			t.Fatal("HTTP 400 must NOT match IsAntigravityBackendPermissionDenied")
		}
		if IsAntigravityBackendPermissionDenied(http.StatusInternalServerError, valid403) {
			t.Fatal("HTTP 500 must NOT match IsAntigravityBackendPermissionDenied")
		}
		// Must REJECT missing/blank status or mismatched status.
		if IsAntigravityBackendPermissionDenied(http.StatusForbidden, []byte(`{"error":{"code":403,"message":"denied"}}`)) {
			t.Fatal("blank status must NOT match IsAntigravityBackendPermissionDenied")
		}
		if IsAntigravityBackendPermissionDenied(http.StatusForbidden, []byte(`{"error":{"code":403,"status":"FAILED_PRECONDITION","message":"denied"}}`)) {
			t.Fatal("non-PERMISSION_DENIED status must NOT match IsAntigravityBackendPermissionDenied")
		}
		// Must REJECT in-band code != 7 and != 403.
		if IsAntigravityBackendPermissionDenied(0, []byte(`{"error":{"code":13,"status":"PERMISSION_DENIED"}}`)) {
			t.Fatal("in-band code=13 must NOT match IsAntigravityBackendPermissionDenied")
		}
		// Must REJECT any ErrorInfo detail or ACCESS_TOKEN_SCOPE_INSUFFICIENT in body.
		if IsAntigravityBackendPermissionDenied(http.StatusForbidden, []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"ACCESS_TOKEN_SCOPE_INSUFFICIENT"}}`)) {
			t.Fatal("body mentioning ACCESS_TOKEN_SCOPE_INSUFFICIENT must NOT match IsAntigravityBackendPermissionDenied")
		}
		if IsAntigravityBackendPermissionDenied(http.StatusForbidden, []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"}]}}`)) {
			t.Fatal("ErrorInfo TOS_VIOLATION must NOT match IsAntigravityBackendPermissionDenied")
		}

		// Strict structured ErrorInfo denials override quoted scope/location strings.
		tosWithQuotedScope := []byte(`{"error":{"code":403,"status":"PERMISSION_DENIED","message":"TOS_VIOLATION (not ACCESS_TOKEN_SCOPE_INSUFFICIENT)","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"LOCATION_NOT_ELIGIBLE","metadata":{"detected_location":"CN"}}]}}`)
		if reason, okStrict := HasAntigravityStrictDenialErrorInfo(tosWithQuotedScope); !okStrict || reason != "TOS_VIOLATION" {
			t.Fatalf("HasAntigravityStrictDenialErrorInfo() = (%q, %v), want (TOS_VIOLATION, true)", reason, okStrict)
		}
		if IsAICodeInsufficientScopeError(http.StatusForbidden, tosWithQuotedScope) {
			t.Fatal("TOS_VIOLATION must override ACCESS_TOKEN_SCOPE_INSUFFICIENT substring")
		}
		if _, okLoc := ParseAntigravityLocationNotEligible(http.StatusForbidden, tosWithQuotedScope); okLoc {
			t.Fatal("TOS_VIOLATION must override LOCATION_NOT_ELIGIBLE")
		}
	})

	t.Run("AntigravityAICodeUserTier ignores generic user_tier and current_tier", func(t *testing.T) {
		authGenericOnly := &cliproxyauth.Auth{
			ID:         "tier-generic-only",
			Attributes: map[string]string{"user_tier": "free-tier", "current_tier": "free-tier"},
			Metadata:   map[string]any{"user_tier": "standard-tier", "current_tier": "free-tier"},
		}
		if got := AntigravityAICodeUserTier(authGenericOnly); got != "" {
			t.Fatalf("AntigravityAICodeUserTier(generic only) = %q, want empty", got)
		}
		authPaid := &cliproxyauth.Auth{
			ID:       "tier-paid",
			Metadata: map[string]any{"user_tier": "free-tier", "paid_tier": "g1-pro-tier"},
		}
		if got := AntigravityAICodeUserTier(authPaid); got != "g1-pro-tier" {
			t.Fatalf("AntigravityAICodeUserTier(paid_tier) = %q, want g1-pro-tier", got)
		}
	})

	t.Run("BeginAntigravityAICodeTokenExchange and CommitAntigravityAICodeTokenIfUnchanged survive cooldown expiry and 9000-key LRU churn", func(t *testing.T) {
		ResetAntigravityAICodeScopeCooldown()
		t.Cleanup(ResetAntigravityAICodeScopeCooldown)

		key := "gen-guard-key"
		t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
		guard0, active0 := BeginAntigravityAICodeTokenExchange(key, t0)
		if active0 || guard0 == nil {
			t.Fatalf("initial BeginAntigravityAICodeTokenExchange = (%v, %v), want (non-nil, false)", guard0, active0)
		}
		defer guard0.Finish()

		// Concurrent cooldown activates while exchange is in flight.
		MarkAntigravityAICodeScopeMissing(key, t0, time.Hour)
		active1, gen1 := AntigravityAICodeScopeCooldownState(key, t0.Add(time.Minute))
		if !active1 || gen1 == 0 {
			t.Fatalf("after mark state = (%v, %d), want (true, >0)", active1, gen1)
		}
		called := false
		if CommitAntigravityAICodeTokenIfUnchanged(guard0, t0.Add(time.Minute), func() { called = true }) {
			t.Fatal("CommitAntigravityAICodeTokenIfUnchanged() succeeded during active cooldown, want false")
		}
		if called {
			t.Fatal("commitFn must not be invoked when cooldown activated")
		}
		// Even after cooldown expires, a stale in-flight exchange started before mark must still be discarded.
		if CommitAntigravityAICodeTokenIfUnchanged(guard0, t0.Add(2*time.Hour), func() { called = true }) {
			t.Fatal("CommitAntigravityAICodeTokenIfUnchanged(stale guard0 after expiry) succeeded, want false")
		}
		if called {
			t.Fatal("commitFn must not be invoked for stale guard after expiry")
		}
		// Churn >8192 unrelated keys to evict key from the bounded cooldown LRU.
		for i := 0; i < antigravityAICodeSharedCooldownCapacity+900; i++ {
			MarkAntigravityAICodeScopeMissing(fmt.Sprintf("churn-key-%d", i), t0, time.Hour)
		}
		if IsAntigravityAICodeScopeCooldown(key, t0.Add(time.Minute)) {
			t.Fatal("expected churn to evict key from bounded cooldown LRU")
		}
		// Pinned guard0 MUST still reject commit despite LRU eviction.
		if CommitAntigravityAICodeTokenIfUnchanged(guard0, t0.Add(time.Minute), func() { called = true }) {
			t.Fatal("CommitAntigravityAICodeTokenIfUnchanged(guard0 after >9000-key LRU churn) succeeded, want false")
		}
		if called {
			t.Fatal("commitFn must not be invoked for invalidated guard after LRU eviction")
		}
		guard0.Finish()
		antigravityAICodeScopeCooldownMu.Lock()
		_, leaked := antigravityAICodeInFlight[key]
		antigravityAICodeScopeCooldownMu.Unlock()
		if leaked {
			t.Fatal("expected guard0.Finish() to remove key from antigravityAICodeInFlight")
		}

		// A fresh exchange started after churn succeeds.
		guard1, activeFresh := BeginAntigravityAICodeTokenExchange(key, t0.Add(2*time.Hour))
		if activeFresh || guard1 == nil {
			t.Fatalf("fresh BeginAntigravityAICodeTokenExchange = (%v, %v), want (non-nil, false)", guard1, activeFresh)
		}
		defer guard1.Finish()
		if !CommitAntigravityAICodeTokenIfUnchanged(guard1, t0.Add(2*time.Hour), func() { called = true }) {
			t.Fatal("CommitAntigravityAICodeTokenIfUnchanged(fresh guard1) = false, want true")
		}
		if !called {
			t.Fatal("commitFn was not invoked on valid commit")
		}
	})
}

func TestAICodeCodecHub2360_M07_M09_M20(t *testing.T) {
	t.Run("M-09 five snake_case GenerationConfig aliases canonicalize to camelCase", func(t *testing.T) {
		doc := ojson.NewDocString(`{
			"model": "gemini-3-flash",
			"request": {
				"contents": [{"role": "user", "parts": [{"text": "hi"}]}],
				"generationConfig": {
					"presence_penalty": 0.25,
					"frequency_penalty": 0.5,
					"response_logprobs": true,
					"response_modalities": ["TEXT", "IMAGE"],
					"media_resolution": "MEDIA_RESOLUTION_HIGH"
				}
			}
		}`)
		CanonicalizeAntigravityAICodeRequestDoc(doc)
		for _, pair := range [][2]string{
			{"presencePenalty", "presence_penalty"},
			{"frequencyPenalty", "frequency_penalty"},
			{"responseLogprobs", "response_logprobs"},
			{"responseModalities", "response_modalities"},
			{"mediaResolution", "media_resolution"},
		} {
			if !doc.Get("request.generationConfig." + pair[0]).Exists() {
				t.Fatalf("missing canonical field %s in %s", pair[0], doc.String())
			}
			if doc.Get("request.generationConfig." + pair[1]).Exists() {
				t.Fatalf("snake_case alias %s was not removed: %s", pair[1], doc.String())
			}
		}
	})

	t.Run("M-09 numeric PromptFeedback.BlockReason 5 shifts to Vertex 6 IMAGE_SAFETY", func(t *testing.T) {
		for code, wantVertex := range map[int64]int64{
			0: 0, 1: 1, 2: 2, 3: 3, 4: 4, 5: 6, 99: 0,
		} {
			if got := MapAICodeBlockReasonToVertex(code); got != wantVertex {
				t.Fatalf("MapAICodeBlockReasonToVertex(%d) = %d, want %d", code, got, wantVertex)
			}
		}
		wrapped := FromAICodeGenerateContentPayload([]byte(`{"candidates":[],"promptFeedback":{"blockReason":5}}`))
		if got := ojson.GetBytesNoCopy(wrapped, "response.promptFeedback.blockReason").String(); got != "IMAGE_SAFETY" {
			t.Fatalf("response.promptFeedback.blockReason = %q, want IMAGE_SAFETY; raw=%s", got, wrapped)
		}
		wrappedStrNum := FromAICodeGenerateContentPayload([]byte(`{"candidates":[],"promptFeedback":{"blockReason":"5"}}`))
		if got := ojson.GetBytesNoCopy(wrappedStrNum, "response.promptFeedback.blockReason").String(); got != "IMAGE_SAFETY" {
			t.Fatalf("string numeric blockReason = %q, want IMAGE_SAFETY; raw=%s", got, wrappedStrNum)
		}
		wrappedNamed := FromAICodeGenerateContentPayload([]byte(`{"candidates":[],"promptFeedback":{"blockReason":"SAFETY"}}`))
		if got := ojson.GetBytesNoCopy(wrappedNamed, "response.promptFeedback.blockReason").String(); got != "SAFETY" {
			t.Fatalf("named blockReason = %q, want SAFETY; raw=%s", got, wrappedNamed)
		}
	})

	t.Run("M-07 applyBusinessAICodeLabelsDoc handles nil extraHeaders safely", func(t *testing.T) {
		doc := ojson.NewDocString(`{"labels":{"request_id":"req-1","prompt_id":"p-1","trajectory_id":"t-1","Custom":"VALUE"}}`)
		applyBusinessAICodeLabelsDoc(doc, "fallback-req", nil)
		if got := doc.Get("labels.Custom").String(); got != "value" {
			t.Fatalf("labels.Custom = %q, want value", got)
		}
		if doc.Get("labels.request_id").Exists() {
			t.Fatalf("expected request_id removed from labels: %s", doc.String())
		}
	})

	t.Run("M-20 GOOGLE_ONE_HELIUM is filtered on both v1internal and v1alpha paths before finalization", func(t *testing.T) {
		for _, rawCredits := range []string{`["GOOGLE_ONE_HELIUM"]`, `[4]`, `["4"]`} {
			// Direct v1internal staging + FinalizePayloadDoc + FrameAntigravityV1InternalDocForContext.
			v1Doc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"enabledCreditTypes":` + rawCredits + `,"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
			stagedV1 := StageAntigravityV1InternalCreditsDoc(v1Doc)
			if v1Doc.Get("request.enabledCreditTypes").Exists() {
				t.Fatalf("StageAntigravityV1InternalCreditsDoc(%s) retained non-CreditType: %s", rawCredits, v1Doc.String())
			}
			fin := NewPayloadFinalizer(&config.Config{}, "antigravity", "gemini-3-flash", "antigravity", "request", v1Doc.Bytes(), cliproxyexecutor.Request{Model: "gemini-3-flash"}, cliproxyexecutor.Options{})
			ctx := WithPayloadFinalizer(context.Background(), fin)
			FinalizePayloadDoc(ctx, v1Doc)
			framedV1 := FrameAntigravityV1InternalDocForContext(ctx, v1Doc, stagedV1)
			if framedV1.Get("enabledCreditTypes").Exists() || framedV1.Get("request.enabledCreditTypes").Exists() {
				t.Fatalf("direct v1internal framed doc emitted enabledCreditTypes for %s: %s", rawCredits, framedV1.String())
			}

			// Standalone FrameAntigravityV1InternalDoc without prior staging.
			directDoc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"enabledCreditTypes":` + rawCredits + `,"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
			framedDirect := FrameAntigravityV1InternalDoc(directDoc)
			if framedDirect.Get("enabledCreditTypes").Exists() || framedDirect.Get("request.enabledCreditTypes").Exists() {
				t.Fatalf("standalone FrameAntigravityV1InternalDoc(%s) emitted enabledCreditTypes: %s", rawCredits, framedDirect.String())
			}

			// v1alpha staging + FinalizePayloadDoc + ToAICodeGenerateContentDocWithOptions.
			alphaDoc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"enabledCreditTypes":` + rawCredits + `,"aicode":{"enabledCredits":` + rawCredits + `},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
			stagedAlpha := StageAntigravityAICodeDefaultsDoc(alphaDoc, AICodeFramingOptions{})
			if alphaDoc.Get("request.enabledCreditTypes").Exists() || alphaDoc.Get("request.aicode.enabledCredits").Exists() {
				t.Fatalf("StageAntigravityAICodeDefaultsDoc(%s) retained non-CreditType: %s", rawCredits, alphaDoc.String())
			}
			alphaFin := NewPayloadFinalizer(&config.Config{}, "antigravity", "gemini-3-flash", "antigravity", "request", alphaDoc.Bytes(), cliproxyexecutor.Request{Model: "gemini-3-flash"}, cliproxyexecutor.Options{})
			alphaCtx := WithPayloadFinalizer(context.Background(), alphaFin)
			FinalizePayloadDoc(alphaCtx, alphaDoc)
			out, _, errConv := ToAICodeGenerateContentDocWithOptions(alphaDoc, AICodeFramingOptions{Staged: &stagedAlpha})
			if errConv != nil {
				t.Fatalf("ToAICodeGenerateContentDocWithOptions(%s) error = %v", rawCredits, errConv)
			}
			if out.Get("aicode.enabledCredits").Exists() {
				t.Fatalf("enabledCreditTypes=%s unexpectedly emitted aicode.enabledCredits: %s", rawCredits, out.String())
			}
		}

		// Mixed array preserves valid GOOGLE_ONE_AI / 1 while stripping GOOGLE_ONE_HELIUM / 4.
		for _, tc := range []struct {
			raw  string
			want string
		}{
			{raw: `["GOOGLE_ONE_HELIUM","GOOGLE_ONE_AI"]`, want: `["GOOGLE_ONE_AI"]`},
			{raw: `[4,1]`, want: `[1]`},
		} {
			mixedDoc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"enabledCreditTypes":` + tc.raw + `,"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
			stagedMixed := StageAntigravityV1InternalCreditsDoc(mixedDoc)
			fin := NewPayloadFinalizer(&config.Config{}, "antigravity", "gemini-3-flash", "antigravity", "request", mixedDoc.Bytes(), cliproxyexecutor.Request{Model: "gemini-3-flash"}, cliproxyexecutor.Options{})
			ctx := WithPayloadFinalizer(context.Background(), fin)
			FinalizePayloadDoc(ctx, mixedDoc)
			framedMixed := FrameAntigravityV1InternalDocForContext(ctx, mixedDoc, stagedMixed)
			if got := framedMixed.Get("enabledCreditTypes").Raw; got != tc.want {
				t.Fatalf("mixed %s framed enabledCreditTypes = %s, want %s", tc.raw, got, tc.want)
			}
		}

		// FinalizePayloadDoc remains the final semantic barrier: explicit user Payload.Override is not overwritten.
		overrideDoc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"enabledCreditTypes":["GOOGLE_ONE_HELIUM"],"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		stagedOverride := StageAntigravityV1InternalCreditsDoc(overrideDoc)
		overrideCfg := &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-3-flash", Protocol: "antigravity"}},
				Params: map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
			}},
		}}
		finOver := NewPayloadFinalizer(overrideCfg, "antigravity", "gemini-3-flash", "antigravity", "request", overrideDoc.Bytes(), cliproxyexecutor.Request{Model: "gemini-3-flash"}, cliproxyexecutor.Options{})
		ctxOver := WithPayloadFinalizer(context.Background(), finOver)
		FinalizePayloadDoc(ctxOver, overrideDoc)
		framedOver := FrameAntigravityV1InternalDocForContext(ctxOver, overrideDoc, stagedOverride)
		if got := framedOver.Get("enabledCreditTypes").Raw; got != `["GOOGLE_ONE_AI"]` {
			t.Fatalf("user Payload.Override enabledCreditTypes = %s, want [\"GOOGLE_ONE_AI\"]", got)
		}
		if errValid := ValidateAntigravityFinalCreditTypesDoc(framedOver); errValid != nil {
			t.Fatalf("ValidateAntigravityFinalCreditTypesDoc(valid GOOGLE_ONE_AI) error = %v, want nil", errValid)
		}
	})

	t.Run("M-20 read-only ValidateAntigravityFinalCreditTypesDoc rejects user Payload.Override injecting GOOGLE_ONE_HELIUM or 4 without mutating doc", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			param  string
			values []any
		}{
			{name: "override_enabledCreditTypes_string", param: "enabledCreditTypes", values: []any{"GOOGLE_ONE_HELIUM"}},
			{name: "override_enabledCreditTypes_numeric4", param: "enabledCreditTypes", values: []any{4}},
			{name: "override_enabledCreditTypes_mixed", param: "enabledCreditTypes", values: []any{"GOOGLE_ONE_AI", 4}},
			{name: "override_aicode_enabledCredits_string", param: "aicode.enabledCredits", values: []any{"GOOGLE_ONE_HELIUM"}},
			{name: "override_aicode_enabledCredits_numeric4", param: "aicode.enabledCredits", values: []any{4}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				overrideCfg := &config.Config{Payload: config.PayloadConfig{
					Override: []config.PayloadRule{{
						Models: []config.PayloadModelRule{{Name: "gemini-3-flash", Protocol: "antigravity"}},
						Params: map[string]any{tc.param: tc.values},
					}},
				}}

				// v1internal path: FinalizePayloadDoc preserves the user rule verbatim, and read-only validation rejects it.
				v1Doc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
				stagedV1 := StageAntigravityV1InternalCreditsDoc(v1Doc)
				finV1 := NewPayloadFinalizer(overrideCfg, "antigravity", "gemini-3-flash", "antigravity", "request", v1Doc.Bytes(), cliproxyexecutor.Request{Model: "gemini-3-flash"}, cliproxyexecutor.Options{})
				ctxV1 := WithPayloadFinalizer(context.Background(), finV1)
				FinalizePayloadDoc(ctxV1, v1Doc)
				framedV1 := FrameAntigravityV1InternalDocForContext(ctxV1, v1Doc, stagedV1)
				beforeRaw := framedV1.String()
				if errVal := ValidateAntigravityFinalCreditTypesDoc(framedV1); errVal == nil {
					t.Fatalf("ValidateAntigravityFinalCreditTypesDoc(%s) = nil, want rejection (doc=%s)", tc.name, beforeRaw)
				}
				if framedV1.String() != beforeRaw {
					t.Fatalf("ValidateAntigravityFinalCreditTypesDoc mutated doc: got %s, want %s", framedV1.String(), beforeRaw)
				}

				// v1alpha path: ToAICodeGenerateContentDocWithOptions rejects post-finalization GOOGLE_ONE_HELIUM / 4.
				alphaDoc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
				stagedAlpha := StageAntigravityAICodeDefaultsDoc(alphaDoc, AICodeFramingOptions{Experience: "exp-test"})
				finAlpha := NewPayloadFinalizer(overrideCfg, "antigravity", "gemini-3-flash", "antigravity", "request", alphaDoc.Bytes(), cliproxyexecutor.Request{Model: "gemini-3-flash"}, cliproxyexecutor.Options{})
				ctxAlpha := WithPayloadFinalizer(context.Background(), finAlpha)
				FinalizePayloadDoc(ctxAlpha, alphaDoc)
				if _, _, errAlpha := ToAICodeGenerateContentDocWithOptions(alphaDoc, AICodeFramingOptions{Staged: &stagedAlpha}); errAlpha == nil {
					t.Fatalf("ToAICodeGenerateContentDocWithOptions(%s) = nil, want rejection", tc.name)
				}
			})
		}
	})
}

func TestAICodeStagedParentAndEntitlementAreNotRestored(t *testing.T) {
	for _, filtered := range []string{"parent", "entitlement", "entitlement.userTier"} {
		t.Run(filtered, func(t *testing.T) {
			doc := ojson.NewDocString(`{"model":"gemini","parent":"top-parent","entitlement":{"userTier":"top-tier"},"request":{}}`)
			opts := AICodeFramingOptions{BusinessMode: true, Parent: "default-parent", UserTier: "default-tier"}
			staged := StageAntigravityAICodeDefaultsDoc(doc, opts)
			opts.Staged = &staged
			if errDelete := doc.Delete("request." + filtered); errDelete != nil {
				t.Fatal(errDelete)
			}
			out, _, errFrame := ToAICodeGenerateContentDocWithOptions(doc, opts)
			if errFrame != nil {
				t.Fatal(errFrame)
			}
			if field := out.Get(filtered); field.Exists() {
				t.Fatalf("filtered %s restored as %s", filtered, field.Raw)
			}
		})
	}
}

func TestAICodeCodecNormalizesNumberedEnumsBeforePayloadRules(t *testing.T) {
	doc := ojson.NewDocString(`{"request":{"tool_config":{"function_calling_config":{"mode":3}},"generation_config":{"thinking_config":{"thinking_level":"3"}}}}`)
	CanonicalizeAntigravityAICodeRequestDoc(doc)
	if errNormalize := NormalizeAntigravityAICodeRequestEnumsDoc(doc); errNormalize != nil {
		t.Fatal(errNormalize)
	}
	if got := doc.Get("request.toolConfig.functionCallingConfig.mode").String(); got != "NONE" {
		t.Errorf("function calling mode = %q, want NONE", got)
	}
	if got := doc.Get("request.generationConfig.thinkingConfig.thinkingLevel").String(); got != "HIGH" {
		t.Errorf("thinking level = %q, want HIGH", got)
	}
	if errSet := doc.Set("request.generationConfig.thinkingConfig.thinkingLevel", 4); errSet != nil {
		t.Fatal(errSet)
	}
	out, _, errFrame := ToAICodeGenerateContentDocWithOptions(doc, AICodeFramingOptions{})
	if errFrame != nil {
		t.Fatal(errFrame)
	}
	if got := out.Get("generationConfig.thinkingConfig.thinkingLevel").Raw; got != "4" {
		t.Errorf("finalized enum rewritten from numeric override to %s", got)
	}
	if errSet := doc.Set("request.generationConfig.thinkingConfig.thinkingLevel", "XHIGH"); errSet != nil {
		t.Fatal(errSet)
	}
	if _, _, errInvalid := ToAICodeGenerateContentDocWithOptions(doc, AICodeFramingOptions{}); errInvalid == nil {
		t.Fatal("codec accepted a thinking level absent from the AICode protocol")
	}
}

func TestAICodeCodecNormalizesSnakeCaseResponseEnums(t *testing.T) {
	result := FromAICodeGenerateContentPayload([]byte(`{"candidates":[{"finish_reason":10,"safety_ratings":[{"category":7},{"category":"10"}]}],"prompt_feedback":{"block_reason":5},"usage_metadata":{"total_token_count":20}}`))
	for path, want := range map[string]string{
		"response.candidates.0.finishReason":             "IMAGE_SAFETY",
		"response.candidates.0.safetyRatings.0.category": "HARM_CATEGORY_HARASSMENT",
		"response.candidates.0.safetyRatings.1.category": "HARM_CATEGORY_DANGEROUS_CONTENT",
		"response.promptFeedback.blockReason":            "IMAGE_SAFETY",
		"response.usageMetadata.total_token_count":       "20",
	} {
		if got := ojson.GetBytes(result, path).String(); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
}

func TestBusinessAICodeCorrelationRequiresAnOrdinaryHeaderValue(t *testing.T) {
	for _, id := range []string{`123`, `"\r\ninvalid"`, `"invalid\u0000"`} {
		doc := ojson.NewDocString(`{"requestId":` + id + `,"request":{}}`)
		_, headers, errFrame := ToAICodeGenerateContentDocWithOptions(doc, AICodeFramingOptions{BusinessMode: true})
		if errFrame != nil {
			t.Fatal(errFrame)
		}
		if got := headers.Get("X-Aicode-Request-Id"); got != "" {
			t.Errorf("invalid correlation value %s was forwarded", id)
		}
	}
}

func TestAntigravityLabelValidationDoesNotMutateLabels(t *testing.T) {
	valid := ojson.NewDocString(`{"request":{"labels":{"risk_policy":"original:value","ordinary":""}}}`)
	invalid := ojson.NewDocString(`{"request":{"labels":{"risk_policy":true,"ordinary":"original:value"}}}`)
	beforeValid, beforeInvalid := valid.String(), invalid.String()
	if errLabels := ValidateAntigravityRequestLabelsDoc(valid); errLabels != nil {
		t.Fatal(errLabels)
	}
	if errLabels := ValidateAntigravityRequestLabelsDoc(invalid); errLabels == nil {
		t.Fatal("non-string label was accepted")
	}
	if valid.String() != beforeValid || invalid.String() != beforeInvalid {
		t.Fatal("label type validation changed the input document")
	}
}

func TestIssue8820AICodeCodecProtoJSONAndControlChars(t *testing.T) {
	t.Run("StageAntigravityAICodeDefaultsDoc and unstaged ToAICodeGenerateContentDoc honor snake_case enabled_credits", func(t *testing.T) {
		paidDoc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"aicode":{"experience":"exp-1","enabled_credits":["OTHER","GOOGLE_ONE_AI"]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		StageAntigravityAICodeDefaultsDoc(paidDoc, AICodeFramingOptions{})
		if got := paidDoc.Get("request.enabledCreditTypes").Raw; got != `["OTHER","GOOGLE_ONE_AI"]` {
			t.Errorf(`StageAntigravityAICodeDefaultsDoc paid request.enabledCreditTypes = %s, want ["OTHER","GOOGLE_ONE_AI"]`, got)
		}
		if paidDoc.Get("request.aicode.enabled_credits").Exists() {
			t.Errorf("StageAntigravityAICodeDefaultsDoc leaked request.aicode.enabled_credits: %s", paidDoc.String())
		}

		nonPaidDoc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"aicode":{"experience":"exp-1","enabled_credits":["OTHER"]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		StageAntigravityAICodeDefaultsDoc(nonPaidDoc, AICodeFramingOptions{})
		if got := nonPaidDoc.Get("request.aicode.enabledCredits").Raw; got != `["OTHER"]` {
			t.Errorf(`StageAntigravityAICodeDefaultsDoc non-paid request.aicode.enabledCredits = %s, want ["OTHER"]`, got)
		}

		unstagedDoc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"aicode":{"experience":"exp-1","enabled_credits":["GOOGLE_ONE_AI"]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		flatDoc, _, errFrame := ToAICodeGenerateContentDoc(unstagedDoc, "", "", false)
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDoc() error = %v", errFrame)
		}
		if got := flatDoc.Get("aicode.enabledCredits").Raw; got != `["GOOGLE_ONE_AI"]` {
			t.Errorf(`unstaged ToAICodeGenerateContentDoc aicode.enabledCredits = %s, want ["GOOGLE_ONE_AI"]`, got)
		}
		if flatDoc.Get("aicode.enabled_credits").Exists() {
			t.Errorf("unstaged ToAICodeGenerateContentDoc leaked aicode.enabled_credits: %s", flatDoc.String())
		}

		missingExpDoc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"aicode":{"enabled_credits":["OTHER"]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		if _, _, errMissing := ToAICodeGenerateContentDoc(missingExpDoc, "", "", false); errMissing == nil {
			t.Errorf("unstaged ToAICodeGenerateContentDoc accepted non-empty aicode.enabled_credits without experience")
		}

		topEmptyWinsDoc := ojson.NewDocString(`{"model":"gemini-3-flash","aicode":{"enabledCredits":[]},"request":{"aicode":{"experience":"exp-1","enabled_credits":["GOOGLE_ONE_AI"]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		flatTopEmpty, _, errTopEmpty := ToAICodeGenerateContentDoc(topEmptyWinsDoc, "", "", false)
		if errTopEmpty != nil {
			t.Fatalf("ToAICodeGenerateContentDoc(top-level empty enabledCredits) error = %v", errTopEmpty)
		}
		if AntigravityAICodeDocHasPaidCredits(flatTopEmpty) || flatTopEmpty.Get("aicode.enabledCredits").Exists() {
			t.Errorf("unstaged ToAICodeGenerateContentDoc re-enabled credits despite top-level aicode.enabledCredits=[]: %s", flatTopEmpty.String())
		}

		topEmptyNoExpDoc := ojson.NewDocString(`{"model":"gemini-3-flash","aicode":{"enabledCredits":[]},"request":{"aicode":{"enabled_credits":["OTHER"]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		flatTopEmptyNoExp, _, errTopEmptyNoExp := ToAICodeGenerateContentDoc(topEmptyNoExpDoc, "", "", false)
		if errTopEmptyNoExp != nil {
			t.Fatalf("ToAICodeGenerateContentDoc(top-level empty enabledCredits without experience) error = %v", errTopEmptyNoExp)
		}
		if flatTopEmptyNoExp.Get("aicode").Exists() || flatTopEmptyNoExp.Get("model").String() != "gemini-3-flash" {
			t.Errorf("expected model arm without credits when top-level aicode.enabledCredits=[], got %s", flatTopEmptyNoExp.String())
		}
	})

	t.Run("validateAICodeThinkingConfigDoc rejects conflicts in thinking_config and generation_config without mutating doc", func(t *testing.T) {
		sameObjDoc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinking_config":{"thinking_level":"HIGH","thinking_budget":1024}}}}`)
		beforeSame := sameObjDoc.String()
		if _, _, errSame := ToAICodeGenerateContentDoc(sameObjDoc, "", "", false); errSame == nil {
			t.Errorf("expected thinkingConfig conflict error for generationConfig.thinking_config")
		}
		if sameObjDoc.String() != beforeSame {
			t.Errorf("ToAICodeGenerateContentDoc mutated doc on thinking_config conflict")
		}

		crossObjDoc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"},"thinking_config":{"thinking_budget":1024}}}}`)
		if _, _, errCross := ToAICodeGenerateContentDoc(crossObjDoc, "", "", false); errCross == nil {
			t.Errorf("expected thinkingConfig conflict error across thinkingConfig and thinking_config")
		}

		snakeGenDoc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generation_config":{"thinking_config":{"thinking_level":"HIGH","thinking_budget":1024}}}}`)
		beforeSnakeGen := snakeGenDoc.String()
		if _, _, errSnakeGen := ToAICodeGenerateContentDoc(snakeGenDoc, "", "", false); errSnakeGen == nil {
			t.Errorf("expected thinkingConfig conflict error for request.generation_config.thinking_config via ToAICodeGenerateContentDoc")
		}
		if snakeGenDoc.String() != beforeSnakeGen {
			t.Errorf("ToAICodeGenerateContentDoc mutated doc on request.generation_config.thinking_config conflict")
		}

		crossGenDoc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}},"generation_config":{"thinking_config":{"thinking_budget":1024}}}}`)
		if _, _, errCrossGen := ToAICodeGenerateContentDoc(crossGenDoc, "", "", false); errCrossGen == nil {
			t.Errorf("expected thinkingConfig conflict error across request.generationConfig and request.generation_config")
		}
	})

	t.Run("applyBusinessAICodeLabelsDoc uses aicodeCorrelationID for prompt_id and trajectory_id", func(t *testing.T) {
		ctrlDoc := ojson.NewDocString(`{"model":"gemini-3-flash","request":{"labels":{"prompt_id":"prompt\u0000bad","trajectory_id":"traj\u001fbad","request_id":"req-ok"}}}`)
		_, headers, errFrame := ToAICodeGenerateContentDocWithOptions(ctrlDoc, AICodeFramingOptions{BusinessMode: true})
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDocWithOptions() error = %v", errFrame)
		}
		if got := headers.Get("X-Aicode-Prompt-Id"); got != "" {
			t.Errorf("X-Aicode-Prompt-Id forwarded control character value %q", got)
		}
		if got := headers.Get("X-Aicode-Trajectory-Id"); got != "" {
			t.Errorf("X-Aicode-Trajectory-Id forwarded control character value %q", got)
		}
		if got := headers.Get("X-Aicode-Request-Id"); got != "req-ok" {
			t.Errorf("X-Aicode-Request-Id = %q, want req-ok", got)
		}

		directDoc := ojson.NewDocString(`{"labels":{"prompt_id":123,"trajectory_id":true}}`)
		directHeaders := make(http.Header)
		applyBusinessAICodeLabelsDoc(directDoc, "", directHeaders)
		if got := directHeaders.Get("X-Aicode-Prompt-Id"); got != "" {
			t.Errorf("direct X-Aicode-Prompt-Id forwarded non-string value %q", got)
		}
		if got := directHeaders.Get("X-Aicode-Trajectory-Id"); got != "" {
			t.Errorf("direct X-Aicode-Trajectory-Id forwarded non-string value %q", got)
		}
	})

	t.Run("FromAICodeGenerateContentPayload preserves snake_case credit_usage_metadata and trace_id", func(t *testing.T) {
		flat := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finish_reason":"STOP"}],"credit_usage_metadata":{"consumed_credits":[{"credit_type":"GOOGLE_ONE_AI","credit_amount":3}],"remaining_credits":[{"credit_type":"GOOGLE_ONE_AI","credit_amount":97}]},"trace_id":"trace-snake-1","metadata":{"k":"v"}}`)
		nested := FromAICodeGenerateContentPayload(flat)
		if got := ojson.GetBytesNoCopy(nested, "consumedCredits.0.credit_amount").Int(); got != 3 {
			t.Errorf("consumedCredits.0.credit_amount = %d, want 3 (nested=%s)", got, string(nested))
		}
		if got := ojson.GetBytesNoCopy(nested, "remainingCredits.0.credit_amount").Int(); got != 97 {
			t.Errorf("remainingCredits.0.credit_amount = %d, want 97 (nested=%s)", got, string(nested))
		}
		if got := ojson.GetBytesNoCopy(nested, "traceId").String(); got != "trace-snake-1" {
			t.Errorf("traceId = %q, want trace-snake-1 (nested=%s)", got, string(nested))
		}
		if got := ojson.GetBytesNoCopy(nested, "metadata.k").String(); got != "v" {
			t.Errorf("metadata.k = %q, want v (nested=%s)", got, string(nested))
		}

		creditOnly := []byte(`{"credit_usage_metadata":{"consumed_credits":[{"credit_type":"GOOGLE_ONE_AI","credit_amount":1}],"remaining_credits":[{"credit_type":"GOOGLE_ONE_AI","credit_amount":99}]}}`)
		nestedCreditOnly := FromAICodeGenerateContentPayload(creditOnly)
		if !ojson.GetBytesNoCopy(nestedCreditOnly, "response").IsObject() {
			t.Errorf("credit_usage_metadata-only payload was not wrapped: %s", string(nestedCreditOnly))
		}
		if got := ojson.GetBytesNoCopy(nestedCreditOnly, "consumedCredits.0.credit_amount").Int(); got != 1 {
			t.Errorf("credit-only consumedCredits.0.credit_amount = %d, want 1 (nested=%s)", got, string(nestedCreditOnly))
		}
	})

	t.Run("CanonicalizeAntigravityAICodeRequestDoc promotes thinking_level over blank thinkingLevel", func(t *testing.T) {
		sameObj := ojson.NewDocString(`{"request":{"generationConfig":{"thinkingConfig":{"thinkingLevel":"","thinking_level":"XHIGH"}}}}`)
		CanonicalizeAntigravityAICodeRequestDoc(sameObj)
		if got := sameObj.Get("request.generationConfig.thinkingConfig.thinkingLevel").String(); got != "XHIGH" {
			t.Errorf("same-object thinkingLevel = %q, want XHIGH (doc=%s)", got, sameObj.String())
		}

		crossObj := ojson.NewDocString(`{"request":{"generationConfig":{"thinkingConfig":{"thinkingLevel":"   "}},"generation_config":{"thinking_config":{"thinking_level":"XHIGH"}}}}`)
		CanonicalizeAntigravityAICodeRequestDoc(crossObj)
		if got := crossObj.Get("request.generationConfig.thinkingConfig.thinkingLevel").String(); got != "XHIGH" {
			t.Errorf("cross-object thinkingLevel = %q, want XHIGH (doc=%s)", got, crossObj.String())
		}
	})

	t.Run("CanonicalizeAntigravityAICodeRequestDoc folds snake_case image_config without duplicate proto-JSON keys", func(t *testing.T) {
		doc := ojson.NewDocString(`{"generation_config":{"image_config":{"aspect_ratio":"16:9","image_size":"8K","image_output_options":{"mime_type":"image/png","compression_quality":90}}}}`)
		CanonicalizeAntigravityAICodeRequestDoc(doc)
		if doc.Get("generation_config").Exists() || doc.Get("request.generation_config").Exists() || doc.Get("request.generationConfig.image_config").Exists() {
			t.Fatalf("snake_case image_config alias remained after canonicalization: %s", doc.String())
		}
		if got := doc.Get("request.generationConfig.imageConfig.aspectRatio").String(); got != "16:9" {
			t.Fatalf("aspectRatio = %q, want 16:9 (doc=%s)", got, doc.String())
		}
		if got := doc.Get("request.generationConfig.imageConfig.imageSize").String(); got != "8K" {
			t.Fatalf("imageSize = %q, want 8K (doc=%s)", got, doc.String())
		}
		if got := doc.Get("request.generationConfig.imageConfig.imageOutputOptions.mimeType").String(); got != "image/png" {
			t.Fatalf("mimeType = %q, want image/png (doc=%s)", got, doc.String())
		}
		if got := doc.Get("request.generationConfig.imageConfig.imageOutputOptions.compressionQuality").Int(); got != 90 {
			t.Fatalf("compressionQuality = %d, want 90 (doc=%s)", got, doc.String())
		}
		if doc.Get("request.generationConfig.imageConfig.image_size").Exists() || doc.Get("request.generationConfig.imageConfig.image_output_options").Exists() {
			t.Fatalf("nested snake_case imageConfig keys leaked: %s", doc.String())
		}
	})
}

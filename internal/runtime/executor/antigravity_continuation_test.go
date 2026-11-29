package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityContinuationDocStripsExactFiveFields(t *testing.T) {
	if helps.AntigravityMaxContinuationLegs != 32 {
		t.Fatalf("AntigravityMaxContinuationLegs = %d, want 32", helps.AntigravityMaxContinuationLegs)
	}
	if helps.AntigravityMaxContinuationRetriesPerLeg != 3 {
		t.Fatalf("AntigravityMaxContinuationRetriesPerLeg = %d, want 3", helps.AntigravityMaxContinuationRetriesPerLeg)
	}
	if helps.AntigravityContinuationInitialBackoff != 100*time.Millisecond {
		t.Fatalf("AntigravityContinuationInitialBackoff = %s, want 100ms", helps.AntigravityContinuationInitialBackoff)
	}

	if !helps.IsNonTerminalAntigravityFinishReason("CONTINUATION") ||
		!helps.IsNonTerminalAntigravityFinishReason("  continuation ") {
		t.Fatal("IsNonTerminalAntigravityFinishReason should return true for CONTINUATION")
	}
	if helps.IsNonTerminalAntigravityFinishReason("STOP") ||
		helps.IsNonTerminalAntigravityFinishReason("MAX_TOKENS") ||
		helps.IsNonTerminalAntigravityFinishReason("") {
		t.Fatal("IsNonTerminalAntigravityFinishReason should return false for terminal or empty finishReason")
	}

	raw := []byte(`{
		"project": "proj-123",
		"model": "gemini-4-carbon-high",
		"requestId": "agent/req-1",
		"userAgent": "antigravity",
		"requestType": "agent",
		"enabledCreditTypes": ["GOOGLE_ONE_AI"],
		"request": {
			"contents": [{"role": "user", "parts": [{"text": "write a long story"}]}],
			"tools": [{"functionDeclarations": [{"name": "read_file"}]}],
			"systemInstruction": {"role": "user", "parts": [{"text": "system"}]},
			"system_instruction": {"role": "user", "parts": [{"text": "snake-system"}]},
			"generationConfig": {"maxOutputTokens": 4096, "thinkingConfig": {"includeThoughts": true}},
			"generation_config": {"temperature": 0.5},
			"continuationToken": "stale-token",
			"continuation_token": "stale-snake-token",
			"labels": {"cascade_id": "casc-1", "model_enum": "MODEL_PLACEHOLDER_M667"},
			"sessionId": "sess-1",
			"toolConfig": {"functionCallingConfig": {"mode": "VALIDATED"}}
		}
	}`)
	baseDoc := ojson.NewDoc(raw)
	contDoc := helps.BuildAntigravityContinuationDoc(baseDoc, "next-token-base64==")

	// Base doc must remain untouched (cloned cleanly).
	if !baseDoc.Get("request.contents").Exists() {
		t.Fatal("baseDoc was mutated: request.contents removed")
	}
	if got := baseDoc.Get("request.continuationToken").String(); got != "stale-token" {
		t.Fatalf("baseDoc continuationToken = %q, want stale-token", got)
	}

	// Verify exact 5 fields (including snake_case spellings) are removed.
	for _, deletedPath := range []string{
		"request.contents",
		"request.tools",
		"request.systemInstruction",
		"request.system_instruction",
		"request.generationConfig",
		"request.generation_config",
		"request.continuation_token",
	} {
		if contDoc.Get(deletedPath).Exists() {
			t.Fatalf("continuation doc still contains %s: %s", deletedPath, contDoc.String())
		}
	}

	// Verify new continuationToken is set.
	if got := contDoc.Get("request.continuationToken").String(); got != "next-token-base64==" {
		t.Fatalf("request.continuationToken = %q, want next-token-base64==", got)
	}

	// Verify all envelope and non-omitted request fields are preserved.
	checks := map[string]string{
		"project":                   "proj-123",
		"model":                     "gemini-4-carbon-high",
		"requestId":                 "agent/req-1",
		"userAgent":                 "antigravity",
		"requestType":               "agent",
		"enabledCreditTypes.0":      "GOOGLE_ONE_AI",
		"request.labels.cascade_id": "casc-1",
		"request.labels.model_enum": "MODEL_PLACEHOLDER_M667",
		"request.sessionId":         "sess-1",
		"request.toolConfig.functionCallingConfig.mode": "VALIDATED",
	}
	for path, want := range checks {
		if got := contDoc.Get(path).String(); got != want {
			t.Fatalf("continuation doc %s = %q, want %q", path, got, want)
		}
	}

	// Verify flat top-level document handling (no nested request object).
	flatBase := ojson.NewDocString(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{}],"systemInstruction":{},"generationConfig":{},"sessionId":"flat-sess","toolConfig":{"functionCallingConfig":{"mode":"AUTO"}}}`)
	flatCont := helps.BuildAntigravityContinuationDoc(flatBase, "flat-tok-2")
	for _, deletedPath := range []string{"contents", "tools", "systemInstruction", "generationConfig"} {
		if flatCont.Get(deletedPath).Exists() {
			t.Fatalf("flat continuation doc still contains %s: %s", deletedPath, flatCont.String())
		}
	}
	if got := flatCont.Get("continuationToken").String(); got != "flat-tok-2" {
		t.Fatalf("flat continuationToken = %q, want flat-tok-2", got)
	}
	if got := flatCont.Get("sessionId").String(); got != "flat-sess" {
		t.Fatalf("flat sessionId = %q, want flat-sess", got)
	}

	// Verify ExtractAntigravityContinuationToken for both nested and top-level payloads.
	tok, isCont := helps.ExtractAntigravityContinuationToken([]byte(`{"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-nested"}]}}`))
	if !isCont || tok != "tok-nested" {
		t.Fatalf("ExtractAntigravityContinuationToken(nested) = (%q, %v), want (tok-nested, true)", tok, isCont)
	}
	tok, isCont = helps.ExtractAntigravityContinuationToken([]byte(`{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-top"}]}`))
	if !isCont || tok != "tok-top" {
		t.Fatalf("ExtractAntigravityContinuationToken(top) = (%q, %v), want (tok-top, true)", tok, isCont)
	}
	tok, isCont = helps.ExtractAntigravityContinuationToken([]byte(`{"response":{"candidates":[{"finishReason":"STOP"}]}}`))
	if isCont || tok != "" {
		t.Fatalf("ExtractAntigravityContinuationToken(STOP) = (%q, %v), want (\"\", false)", tok, isCont)
	}

	// Verify SynthesizeAntigravityMaxTokensPayload.
	synth := helps.SynthesizeAntigravityMaxTokensPayload([]byte(`{"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-33"}],"modelVersion":"gemini-4-carbon-high"}}`))
	if got := ojson.GetBytesNoCopy(synth, "response.candidates.0.finishReason").String(); got != "MAX_TOKENS" {
		t.Fatalf("synthesized finishReason = %q, want MAX_TOKENS", got)
	}
	if ojson.GetBytesNoCopy(synth, "response.candidates.0.continuationToken").Exists() {
		t.Fatalf("synthesized payload must delete continuationToken: %s", synth)
	}
}

func TestAntigravityStreamContinuationNonNativeAutoResumes(t *testing.T) {
	t.Run("openai_3_legs_with_mid_leg_503_retry_usage_and_replay_commit", func(t *testing.T) {
		sleeps := installFakeTPUSleeper(t, nil)
		const (
			model     = "gemini-3.7-flash"
			sessionID = "cont-stream-openai-sess-1"
		)

		var reqCount atomic.Int32
		var mu sync.Mutex
		var seenBodies [][]byte
		var seenAuthHeaders []string
		var replayFoundDuringLeg2 bool
		var replayFoundDuringLeg3 bool
		var auth *cliproxyauth.Auth

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			n := reqCount.Add(1)
			mu.Lock()
			seenBodies = append(seenBodies, body)
			seenAuthHeaders = append(seenAuthHeaders, r.Header.Get("Authorization"))
			mu.Unlock()

			replayKey := testAntigravityScopedReplayKey(auth, "responses:"+sessionID)
			switch n {
			case 1:
				// Leg 1: emits thinking + text + CONTINUATION
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"thought\":true,\"text\":\"plan\",\"thoughtSignature\":\""+issue4959GeminiThoughtSignature()+"\"},{\"text\":\"Hello \"}]},\"finishReason\":\"CONTINUATION\",\"continuationToken\":\"tok-leg-2\"}],\"usageMetadata\":{\"promptTokenCount\":100,\"candidatesTokenCount\":10,\"thoughtsTokenCount\":4,\"totalTokenCount\":114},\"modelVersion\":\"gemini-3.7-flash\",\"responseId\":\"resp-cont-1\"}}\n\n")
			case 2:
				// Leg 2 attempt 1: verify replay has NOT committed yet on CONTINUATION, then fail with 503 MODEL_CAPACITY_EXHAUSTED
				if items, ok := internalcache.GetAntigravityReasoningReplayItems(model, replayKey); ok && len(items) > 0 {
					mu.Lock()
					replayFoundDuringLeg2 = true
					mu.Unlock()
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"code":503,"status":"UNAVAILABLE","message":"capacity","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}]}}`)
			case 3:
				// Leg 2 retry: succeeds with CONTINUATION
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"world \"}]},\"finishReason\":\"CONTINUATION\",\"continuationToken\":\"tok-leg-3\"}],\"usageMetadata\":{\"promptTokenCount\":0,\"candidatesTokenCount\":15,\"thoughtsTokenCount\":3,\"totalTokenCount\":18},\"modelVersion\":\"gemini-3.7-flash\",\"responseId\":\"resp-cont-1\"}}\n\n")
			case 4:
				// Leg 3: still verify replay not committed before STOP, then emit final STOP
				if items, ok := internalcache.GetAntigravityReasoningReplayItems(model, replayKey); ok && len(items) > 0 {
					mu.Lock()
					replayFoundDuringLeg3 = true
					mu.Unlock()
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"done!\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":0,\"candidatesTokenCount\":20,\"thoughtsTokenCount\":2,\"totalTokenCount\":22},\"modelVersion\":\"gemini-3.7-flash\",\"responseId\":\"resp-cont-1\"}}\n\n")
			default:
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		defer server.Close()

		auth = newIssue7882Auth("cont-openai-auth", server.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

		exec := NewAntigravityExecutor(&config.Config{})
		result, errExec := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"gemini-3.7-flash","stream":true,"messages":[{"role":"user","content":"say hello world done"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
			Headers:        http.Header{"Session-Id": []string{sessionID}},
		})
		if errExec != nil {
			t.Fatalf("ExecuteStream() error = %v", errExec)
		}

		var contentText strings.Builder
		var finishReasons []string
		var finalPromptTokens, finalCompletionTokens, finalTotalTokens int64
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected stream error: %v", chunk.Err)
			}
			for _, line := range bytes.Split(chunk.Payload, []byte("\n")) {
				p := helps.JSONPayload(line)
				if len(p) == 0 {
					continue
				}
				if delta := ojson.GetBytesNoCopy(p, "choices.0.delta.content"); delta.Type == ojson.String {
					contentText.WriteString(delta.String())
				}
				if fr := ojson.GetBytesNoCopy(p, "choices.0.finish_reason"); fr.Type == ojson.String && fr.String() != "" {
					finishReasons = append(finishReasons, fr.String())
				}
				if u := ojson.GetBytesNoCopy(p, "usage"); u.IsObject() {
					finalPromptTokens = u.Get("prompt_tokens").Int()
					finalCompletionTokens = u.Get("completion_tokens").Int()
					finalTotalTokens = u.Get("total_tokens").Int()
				}
			}
		}

		if got := contentText.String(); got != "Hello world done!" {
			t.Fatalf("concatenated text = %q, want %q", got, "Hello world done!")
		}
		if len(finishReasons) != 1 || finishReasons[0] != "stop" {
			t.Fatalf("finish_reasons = %v, want single [\"stop\"] (no premature finish mid-continuation)", finishReasons)
		}
		// Accumulated usage across 3 legs: prompt=100, candidates=10+15+20=45, thoughts=4+3+2=9, total=114+18+22=154.
		if finalPromptTokens != 100 || finalTotalTokens != 154 || finalCompletionTokens != 54 {
			t.Fatalf("accumulated OpenAI usage = (prompt=%d, completion=%d, total=%d), want (100, 54, 154)", finalPromptTokens, finalCompletionTokens, finalTotalTokens)
		}
		if got := reqCount.Load(); got != 4 {
			t.Fatalf("upstream request count = %d, want 4 (leg1 + leg2_503 + leg2_retry + leg3)", got)
		}
		wantSleeps := []time.Duration{100 * time.Millisecond}
		if !reflect.DeepEqual(*sleeps, wantSleeps) {
			t.Fatalf("sleeps = %v, want %v", *sleeps, wantSleeps)
		}
		// All 4 requests must use the exact same Authorization header (same bound auth).
		for i, hdr := range seenAuthHeaders {
			if hdr != seenAuthHeaders[0] || hdr == "" {
				t.Fatalf("request %d Authorization = %q, want %q", i+1, hdr, seenAuthHeaders[0])
			}
		}
		// Leg 2 initial and Leg 2 retry must carry identical body with tok-leg-2 and omitted 5 fields.
		if !bytes.Equal(seenBodies[1], seenBodies[2]) {
			t.Fatalf("leg 2 retry body differed from leg 2 initial body:\nleg2=%s\nretry=%s", seenBodies[1], seenBodies[2])
		}
		for idx, wantTok := range map[int]string{1: "tok-leg-2", 2: "tok-leg-2", 3: "tok-leg-3"} {
			b := seenBodies[idx]
			if got := ojson.GetBytesNoCopy(b, "request.continuationToken").String(); got != wantTok {
				t.Fatalf("req[%d] request.continuationToken = %q, want %q", idx, got, wantTok)
			}
			for _, omitted := range []string{"request.contents", "request.tools", "request.systemInstruction", "request.generationConfig"} {
				if ojson.GetBytesNoCopy(b, omitted).Exists() {
					t.Fatalf("req[%d] must omit %s, got: %s", idx, omitted, b)
				}
			}
			if got := ojson.GetBytesNoCopy(b, "requestId").String(); got != ojson.GetBytesNoCopy(seenBodies[0], "requestId").String() {
				t.Fatalf("req[%d] requestId = %q, want leg-1 requestId %q", idx, got, ojson.GetBytesNoCopy(seenBodies[0], "requestId").String())
			}
			if got := ojson.GetBytesNoCopy(b, "request.sessionId").String(); got != ojson.GetBytesNoCopy(seenBodies[0], "request.sessionId").String() {
				t.Fatalf("req[%d] sessionId = %q, want leg-1 sessionId %q", idx, got, ojson.GetBytesNoCopy(seenBodies[0], "request.sessionId").String())
			}
		}
		if replayFoundDuringLeg2 || replayFoundDuringLeg3 {
			t.Fatalf("replayAccumulator committed prematurely before terminal STOP (leg2=%v, leg3=%v)", replayFoundDuringLeg2, replayFoundDuringLeg3)
		}
		replayKey := testAntigravityScopedReplayKey(auth, "responses:"+sessionID)
		if items, ok := internalcache.GetAntigravityReasoningReplayItems(model, replayKey); !ok || len(items) == 0 {
			t.Fatalf("replayAccumulator did not commit after terminal STOP (ok=%v, len=%d)", ok, len(items))
		}
	})

	t.Run("claude_stream_does_not_emit_premature_message_stop", func(t *testing.T) {
		_ = installFakeTPUSleeper(t, nil)
		var reqCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			n := reqCount.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if n == 1 {
				_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Alpha \"}]},\"finishReason\":\"CONTINUATION\",\"continuationToken\":\"c-tok-2\"}],\"usageMetadata\":{\"promptTokenCount\":50,\"candidatesTokenCount\":5,\"totalTokenCount\":55},\"modelVersion\":\"claude-sonnet-4-6\",\"responseId\":\"resp-cl-1\"}}\n\n")
				return
			}
			_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Beta\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":0,\"candidatesTokenCount\":7,\"totalTokenCount\":7},\"modelVersion\":\"claude-sonnet-4-6\",\"responseId\":\"resp-cl-1\"}}\n\n")
		}))
		defer server.Close()

		auth := newIssue7882Auth("cont-claude-stream-auth", server.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

		exec := NewAntigravityExecutor(&config.Config{})
		result, errExec := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "claude-sonnet-4-6",
			Payload: []byte(`{"model":"claude-sonnet-4-6","stream":true,"max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatClaude,
			ResponseFormat: sdktranslator.FormatClaude,
			Stream:         true,
		})
		if errExec != nil {
			t.Fatalf("ExecuteStream() error = %v", errExec)
		}

		var textOut strings.Builder
		messageStopCount := 0
		var finalOutputTokens int64
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected stream error: %v", chunk.Err)
			}
			for _, line := range bytes.Split(chunk.Payload, []byte("\n")) {
				p := helps.JSONPayload(line)
				if len(p) == 0 {
					continue
				}
				switch ojson.GetBytesNoCopy(p, "type").String() {
				case "content_block_delta":
					if ojson.GetBytesNoCopy(p, "delta.type").String() == "text_delta" {
						textOut.WriteString(ojson.GetBytesNoCopy(p, "delta.text").String())
					}
				case "message_delta":
					if outTok := ojson.GetBytesNoCopy(p, "usage.output_tokens"); outTok.Exists() {
						finalOutputTokens = outTok.Int()
					}
				case "message_stop":
					messageStopCount++
				}
			}
		}
		if got := textOut.String(); got != "Alpha Beta" {
			t.Fatalf("Claude stream text = %q, want %q", got, "Alpha Beta")
		}
		if messageStopCount != 1 {
			t.Fatalf("message_stop count = %d, want 1", messageStopCount)
		}
		if finalOutputTokens != 12 {
			t.Fatalf("Claude final output_tokens = %d, want 12 (5+7)", finalOutputTokens)
		}
	})

	t.Run("finalize_payload_rules_preserved_on_leg2_without_reinserting_omitted_fields", func(t *testing.T) {
		_ = installFakeTPUSleeper(t, nil)
		var reqCount atomic.Int32
		var mu sync.Mutex
		var seenBodies [][]byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			n := reqCount.Add(1)
			mu.Lock()
			seenBodies = append(seenBodies, b)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if n == 1 {
				_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"p1\"}]},\"finishReason\":\"CONTINUATION\",\"continuationToken\":\"fin-tok-2\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":2,\"totalTokenCount\":12}}}\n\n")
				return
			}
			_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"p2\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":0,\"candidatesTokenCount\":3,\"totalTokenCount\":3}}}\n\n")
		}))
		defer server.Close()

		auth := newIssue7882Auth("cont-finalize-barrier-auth", server.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-4-carbon-high", Protocol: "antigravity"}},
					Params: map[string]any{
						"labels.custom_rule":           "keep-me",
						"generationConfig.temperature": 0.25,
					},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		result, errExec := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: []byte(`{"model":"gemini-4-carbon-high","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errExec != nil {
			t.Fatalf("ExecuteStream() error = %v", errExec)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected stream error: %v", chunk.Err)
			}
		}
		if len(seenBodies) != 2 {
			t.Fatalf("request count = %d, want 2", len(seenBodies))
		}
		// Leg 1 has finalized temperature & custom label.
		if got := ojson.GetBytesNoCopy(seenBodies[0], "request.generationConfig.temperature").Float(); got != 0.25 {
			t.Fatalf("leg 1 temperature = %v, want 0.25", got)
		}
		if got := ojson.GetBytesNoCopy(seenBodies[0], "request.labels.custom_rule").String(); got != "keep-me" {
			t.Fatalf("leg 1 custom_rule = %q, want keep-me", got)
		}
		// Leg 2 runs FinalizePayloadDoc as final semantic barrier: explicit user override rules apply,
		// while omitted built-in fields (contents, tools, systemInstruction) are not reinserted.
		if got := ojson.GetBytesNoCopy(seenBodies[1], "request.labels.custom_rule").String(); got != "keep-me" {
			t.Fatalf("leg 2 custom_rule = %q, want keep-me", got)
		}
		if got := ojson.GetBytesNoCopy(seenBodies[1], "request.generationConfig.temperature").Float(); got != 0.25 {
			t.Fatalf("leg 2 FinalizePayloadDoc override temperature = %v, want 0.25", got)
		}
		for _, omitted := range []string{"request.contents", "request.tools", "request.systemInstruction"} {
			if ojson.GetBytesNoCopy(seenBodies[1], omitted).Exists() {
				t.Fatalf("leg 2 must not re-insert %s: %s", omitted, seenBodies[1])
			}
		}
	})
}

func TestAntigravityStreamContinuationMax32LegsSynthesizesMaxTokens(t *testing.T) {
	_ = installFakeTPUSleeper(t, nil)
	var reqCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		n := reqCount.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		prompt := 0
		if n == 1 {
			prompt = 100
		}
		_, _ = fmt.Fprintf(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"L%d \"}]},\"finishReason\":\"CONTINUATION\",\"continuationToken\":\"tok-%d\"}],\"usageMetadata\":{\"promptTokenCount\":%d,\"candidatesTokenCount\":2,\"totalTokenCount\":%d},\"modelVersion\":\"gemini-4-carbon-high\",\"responseId\":\"resp-32\"}}\n\n", n, n+1, prompt, prompt+2)
	}))
	defer server.Close()

	auth := newIssue7882Auth("cont-32legs-auth", server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

	exec := NewAntigravityExecutor(&config.Config{})
	result, errExec := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-4-carbon-high",
		Payload: []byte(`{"model":"gemini-4-carbon-high","stream":true,"messages":[{"role":"user","content":"go forever"}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	})
	if errExec != nil {
		t.Fatalf("ExecuteStream() error = %v", errExec)
	}

	var textOut strings.Builder
	var finishReasons []string
	var nativeFinishReasons []string
	var finalCompletionTokens int64
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected stream error: %v", chunk.Err)
		}
		for _, line := range bytes.Split(chunk.Payload, []byte("\n")) {
			p := helps.JSONPayload(line)
			if len(p) == 0 {
				continue
			}
			if delta := ojson.GetBytesNoCopy(p, "choices.0.delta.content"); delta.Type == ojson.String {
				textOut.WriteString(delta.String())
			}
			if fr := ojson.GetBytesNoCopy(p, "choices.0.finish_reason"); fr.Type == ojson.String && fr.String() != "" {
				finishReasons = append(finishReasons, fr.String())
			}
			if nfr := ojson.GetBytesNoCopy(p, "choices.0.native_finish_reason"); nfr.Type == ojson.String && nfr.String() != "" {
				nativeFinishReasons = append(nativeFinishReasons, nfr.String())
			}
			if u := ojson.GetBytesNoCopy(p, "usage"); u.IsObject() {
				finalCompletionTokens = u.Get("completion_tokens").Int()
			}
		}
	}

	if got := reqCount.Load(); got != 32 {
		t.Fatalf("upstream request count = %d, want 32 (capped at AntigravityMaxContinuationLegs)", got)
	}
	if len(finishReasons) != 1 || finishReasons[0] != "length" {
		t.Fatalf("finish_reasons = %v, want [\"length\"] (from synthesized MAX_TOKENS)", finishReasons)
	}
	if len(nativeFinishReasons) != 1 || nativeFinishReasons[0] != "max_tokens" {
		t.Fatalf("native_finish_reasons = %v, want [\"max_tokens\"]", nativeFinishReasons)
	}
	if !strings.HasPrefix(textOut.String(), "L1 L2 ") || !strings.HasSuffix(textOut.String(), "L32 ") {
		t.Fatalf("concatenated 32-leg text missing expected legs: %q", textOut.String())
	}
	if strings.Contains(textOut.String(), "L32 L32") {
		t.Fatalf("leg 32 content duplicated in synthetic MAX_TOKENS frame: %q", textOut.String())
	}
	if finalCompletionTokens != 64 {
		t.Fatalf("32-leg accumulated completion_tokens = %d, want 64 (32*2)", finalCompletionTokens)
	}
}

func TestAntigravityExecuteClaudeNonStreamContinuationResumes(t *testing.T) {
	sleeps := installFakeTPUSleeper(t, nil)
	var reqCount atomic.Int32
	var mu sync.Mutex
	var seenBodies [][]byte

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n := reqCount.Add(1)
		mu.Lock()
		seenBodies = append(seenBodies, body)
		mu.Unlock()

		switch n {
		case 1:
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"First half \"}]},\"finishReason\":\"CONTINUATION\",\"continuationToken\":\"claude-tok-2\"}],\"usageMetadata\":{\"promptTokenCount\":80,\"candidatesTokenCount\":12,\"totalTokenCount\":92},\"modelVersion\":\"claude-sonnet-4-6\",\"responseId\":\"resp-ns-1\"}}\n\n")
		case 2:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}]}}`)
		case 3:
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"second half.\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":0,\"candidatesTokenCount\":18,\"totalTokenCount\":18},\"modelVersion\":\"claude-sonnet-4-6\",\"responseId\":\"resp-ns-1\"}}\n\n")
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	auth := newIssue7882Auth("cont-claude-nonstream-auth", server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

	exec := NewAntigravityExecutor(&config.Config{})
	resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-sonnet-4-6",
		Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":[{"role":"user","content":"tell me"}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatClaude,
		ResponseFormat: sdktranslator.FormatClaude,
		Stream:         false,
	})
	if errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}

	if got := reqCount.Load(); got != 3 {
		t.Fatalf("upstream request count = %d, want 3 (leg1 + leg2_503 + leg2_retry)", got)
	}
	wantSleeps := []time.Duration{100 * time.Millisecond}
	if !reflect.DeepEqual(*sleeps, wantSleeps) {
		t.Fatalf("sleeps = %v, want %v", *sleeps, wantSleeps)
	}
	if got := ojson.GetBytesNoCopy(resp.Payload, "content.0.text").String(); got != "First half second half." {
		t.Fatalf("non-stream text = %q, want %q; payload=%s", got, "First half second half.", resp.Payload)
	}
	if got := ojson.GetBytesNoCopy(resp.Payload, "stop_reason").String(); got != "end_turn" {
		t.Fatalf("stop_reason = %q, want end_turn; payload=%s", got, resp.Payload)
	}
	if got := ojson.GetBytesNoCopy(resp.Payload, "usage.input_tokens").Int(); got != 80 {
		t.Fatalf("usage.input_tokens = %d, want 80; payload=%s", got, resp.Payload)
	}
	if got := ojson.GetBytesNoCopy(resp.Payload, "usage.output_tokens").Int(); got != 30 {
		t.Fatalf("usage.output_tokens = %d, want 30 (12+18); payload=%s", got, resp.Payload)
	}
	// Leg 2 body must omit the 5 fields and include claude-tok-2.
	if got := ojson.GetBytesNoCopy(seenBodies[1], "request.continuationToken").String(); got != "claude-tok-2" {
		t.Fatalf("leg 2 continuationToken = %q, want claude-tok-2", got)
	}
	for _, omitted := range []string{"request.contents", "request.tools", "request.systemInstruction", "request.generationConfig"} {
		if ojson.GetBytesNoCopy(seenBodies[1], omitted).Exists() {
			t.Fatalf("leg 2 must omit %s, got: %s", omitted, seenBodies[1])
		}
	}
}

func TestAntigravityNativePassthroughContinuationAllowedWithoutContents(t *testing.T) {
	const (
		model     = "gemini-3.7-flash"
		sessionID = "native-cont-sess-42"
	)

	var reqCount atomic.Int32
	var mu sync.Mutex
	var seenBodies [][]byte

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n := reqCount.Add(1)
		mu.Lock()
		seenBodies = append(seenBodies, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if n == 1 {
			_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"thought\":true,\"text\":\"thinking\",\"thoughtSignature\":\"EjQKMg==\"},{\"text\":\"leg1\"}]},\"finishReason\":\"CONTINUATION\",\"continuationToken\":\"native-tok-2\"}],\"usageMetadata\":{\"promptTokenCount\":25,\"candidatesTokenCount\":5,\"totalTokenCount\":30},\"modelVersion\":\"gemini-3.7-flash\",\"responseId\":\"resp-nat-1\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"leg2\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":0,\"candidatesTokenCount\":6,\"totalTokenCount\":6},\"modelVersion\":\"gemini-3.7-flash\",\"responseId\":\"resp-nat-1\"}}\n\n")
	}))
	defer server.Close()

	auth := newIssue7882Auth("native-cont-auth", server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

	exec := NewAntigravityExecutor(&config.Config{})

	// Leg 1: native FormatAntigravity passthrough must forward CONTINUATION and
	// continuationToken transparently in 1 upstream request without committing replay.
	leg1Payload := []byte(`{"project":"proj-1","model":"gemini-3.7-flash","request":{"sessionId":"` + sessionID + `","labels":{"cascade_id":"casc-nat-42"},"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
	res1, err1 := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   model,
		Payload: leg1Payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
		Stream:         true,
	})
	if err1 != nil {
		t.Fatalf("Leg 1 ExecuteStream() error = %v", err1)
	}
	var leg1Out bytes.Buffer
	for chunk := range res1.Chunks {
		if chunk.Err != nil {
			t.Fatalf("Leg 1 stream error: %v", chunk.Err)
		}
		leg1Out.Write(chunk.Payload)
	}
	if got := reqCount.Load(); got != 1 {
		t.Fatalf("native passthrough Leg 1 made %d upstream requests, want 1", got)
	}
	if !bytes.Contains(leg1Out.Bytes(), []byte(`"CONTINUATION"`)) || !bytes.Contains(leg1Out.Bytes(), []byte(`"native-tok-2"`)) {
		t.Fatalf("native passthrough Leg 1 did not transparently forward CONTINUATION + continuationToken: %s", leg1Out.String())
	}
	replayKey := testAntigravityScopedReplayKey(auth, "session:"+sessionID)
	if items, ok := internalcache.GetAntigravityReasoningReplayItems(model, replayKey); ok && len(items) > 0 {
		t.Fatalf("native passthrough Leg 1 committed replay prematurely on CONTINUATION: %d items", len(items))
	}

	// Leg 2: native caller sends only request.continuationToken + envelope (omitting the 5 fields).
	leg2Payload := []byte(`{"project":"proj-1","model":"gemini-3.7-flash","request":{"sessionId":"` + sessionID + `","labels":{"cascade_id":"casc-nat-42"},"continuationToken":"native-tok-2"}}`)

	// Session affinity extraction must resolve the same session identity even when contents is omitted.
	sess1, ok1 := cliproxysession.ExtractSessionInfo(nil, leg1Payload, nil)
	sess2, ok2 := cliproxysession.ExtractSessionInfo(nil, leg2Payload, nil)
	if !ok1 || !ok2 || sess1.SessionID != sess2.SessionID {
		t.Fatalf("ExtractSessionInfo mismatch across native continuation legs: leg1=(%+v,%v) leg2=(%+v,%v)", sess1, ok1, sess2, ok2)
	}

	// Direct boundary guard must also leave continuation doc without contents untouched.
	directDoc := ojson.NewDoc(leg2Payload)
	if ensureAntigravityGeminiBoundaryUserContentDoc(model, directDoc) {
		t.Fatalf("ensureAntigravityGeminiBoundaryUserContentDoc mutated continuation request: %s", directDoc.String())
	}
	if directDoc.Get("request.contents").Exists() {
		t.Fatalf("ensureAntigravityGeminiBoundaryUserContentDoc synthesized request.contents: %s", directDoc.String())
	}

	res2, err2 := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   model,
		Payload: leg2Payload,
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
		Stream:         true,
	})
	if err2 != nil {
		t.Fatalf("Leg 2 ExecuteStream() error = %v", err2)
	}
	var leg2Out bytes.Buffer
	for chunk := range res2.Chunks {
		if chunk.Err != nil {
			t.Fatalf("Leg 2 stream error: %v", chunk.Err)
		}
		leg2Out.Write(chunk.Payload)
	}
	if got := reqCount.Load(); got != 2 {
		t.Fatalf("total upstream requests = %d, want 2", got)
	}
	if !bytes.Contains(leg2Out.Bytes(), []byte(`"STOP"`)) {
		t.Fatalf("native passthrough Leg 2 output missing STOP: %s", leg2Out.String())
	}

	mu.Lock()
	sentLeg2 := seenBodies[1]
	mu.Unlock()
	if got := ojson.GetBytesNoCopy(sentLeg2, "request.continuationToken").String(); got != "native-tok-2" {
		t.Fatalf("upstream Leg 2 request.continuationToken = %q, want native-tok-2", got)
	}
	for _, omitted := range []string{"request.contents", "request.tools", "request.systemInstruction", "request.generationConfig"} {
		if ojson.GetBytesNoCopy(sentLeg2, omitted).Exists() {
			t.Fatalf("upstream native Leg 2 synthesized omitted field %s: %s", omitted, sentLeg2)
		}
	}
}
func TestAntigravityContinuationZeroDelayRetryHonorsMaxRetries(t *testing.T) {
	origSleep := antigravityTPURetrySleep
	antigravityTPURetrySleep = func(_ context.Context, _ time.Duration) error { return nil }
	t.Cleanup(func() { antigravityTPURetrySleep = origSleep })

	var leg2Calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		tok := ojson.GetBytesNoCopy(body, "request.continuationToken").String()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if tok == "" {
			_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part1"}]},"finishReason":"CONTINUATION","continuationToken":"zero-delay-tok"}]}}`+"\n\n")
			return
		}
		n := leg2Calls.Add(1)
		if n > 10 {
			// Guard against infinite retry loops in test execution.
			_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"escaped"}]},"finishReason":"STOP"}]}}`+"\n\n")
			return
		}
		// In-band 503 with explicit RetryInfo.retryDelay == "0s".
		_, _ = io.WriteString(w, "data: "+`{"error":{"code":503,"message":"overloaded","status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0s"}]}}`+"\n\n")
	}))
	defer srv.Close()

	exec := NewAntigravityExecutor(&config.Config{})
	auth := newIssue7882Auth(t.Name(), srv.URL)
	res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3-flash",
		Payload: []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
		Stream:         true,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	var gotErr error
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			gotErr = chunk.Err
		}
	}
	if gotErr == nil {
		t.Fatal("expected stream error after exhausting 0s-delay continuation retries, got nil")
	}
	// Initial leg 2 dial + at most 3 retries = 4 total calls.
	if got := leg2Calls.Load(); got != int32(1+helps.AntigravityMaxContinuationRetriesPerLeg) {
		t.Fatalf("leg2 dial count = %d, want %d (1 initial + %d retries)", got, 1+helps.AntigravityMaxContinuationRetriesPerLeg, helps.AntigravityMaxContinuationRetriesPerLeg)
	}
}

func TestAntigravityContinuationLeg2HonorsFinalizePayloadDocFilterAndOverride(t *testing.T) {
	t.Run("stream_filter_continuationToken_aborts_without_restoring", func(t *testing.T) {
		var upstreamCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part1"}]},"finishReason":"CONTINUATION","continuationToken":"filtered-tok"}]}}`+"\n\n")
		}))
		defer srv.Close()

		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "*", Protocol: "antigravity"}},
					Params: []string{"continuationToken"},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := newIssue7882Auth(t.Name(), srv.URL)
		res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-3-flash",
			Payload: []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var gotErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				gotErr = chunk.Err
			}
		}
		if gotErr == nil || !strings.Contains(gotErr.Error(), "continuationToken") {
			t.Fatalf("expected error mentioning filtered continuationToken, got %v", gotErr)
		}
		if got := upstreamCalls.Load(); got != 1 {
			t.Fatalf("upstream calls = %d, want 1 (filtered leg 2 must not be sent)", got)
		}
	})

	t.Run("claude_nonstream_filter_continuationToken_aborts_without_restoring", func(t *testing.T) {
		var upstreamCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part1"}]},"finishReason":"CONTINUATION","continuationToken":"filtered-claude-tok"}]}}`+"\n\n")
		}))
		defer srv.Close()

		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "*", Protocol: "antigravity"}},
					Params: []string{"continuationToken"},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := newIssue7882Auth(t.Name(), srv.URL)
		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "claude-sonnet-4-6",
			Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatClaude,
			ResponseFormat: sdktranslator.FormatClaude,
		})
		if errExec == nil || !strings.Contains(errExec.Error(), "continuationToken") {
			t.Fatalf("expected error mentioning filtered continuationToken, got %v", errExec)
		}
		if got := upstreamCalls.Load(); got != 1 {
			t.Fatalf("upstream calls = %d, want 1 (filtered leg 2 must not be sent)", got)
		}
	})

	t.Run("stream_override_applies_to_leg2_as_final_barrier", func(t *testing.T) {
		var mu sync.Mutex
		var leg2Body []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if ojson.GetBytesNoCopy(body, "request.continuationToken").String() == "" {
				_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part1"}]},"finishReason":"CONTINUATION","continuationToken":"override-tok"}]}}`+"\n\n")
				return
			}
			mu.Lock()
			leg2Body = bytes.Clone(body)
			mu.Unlock()
			_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part2"}]},"finishReason":"STOP"}]}}`+"\n\n")
		}))
		defer srv.Close()

		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "*", Protocol: "antigravity"}},
					Params: map[string]any{"sessionId": "forced-session-id"},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := newIssue7882Auth(t.Name(), srv.URL)
		res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-3-flash",
			Payload: []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected chunk error: %v", chunk.Err)
			}
		}
		mu.Lock()
		captured := leg2Body
		mu.Unlock()
		if got := ojson.GetBytesNoCopy(captured, "request.sessionId").String(); got != "forced-session-id" {
			t.Fatalf("leg2 request.sessionId = %q, want forced-session-id; body=%s", got, captured)
		}
	})

	t.Run("stream_replace_rule_applied_exactly_once_on_leg2_and_reused_across_retries", func(t *testing.T) {
		_ = installFakeTPUSleeper(t, nil)
		var mu sync.Mutex
		var leg2Bodies [][]byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if ojson.GetBytesNoCopy(body, "request.continuationToken").String() == "" {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part1"}]},"finishReason":"CONTINUATION","continuationToken":"once-tok"}]}}`+"\n\n")
				return
			}
			mu.Lock()
			leg2Bodies = append(leg2Bodies, bytes.Clone(body))
			callNum := len(leg2Bodies)
			mu.Unlock()
			if callNum == 1 {
				// Transient 503 forces a same-leg retry that must reuse the finalized leg-2 bytes.
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"code":503,"message":"retry","status":"UNAVAILABLE"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part2"}]},"finishReason":"STOP"}]}}`+"\n\n")
		}))
		defer srv.Close()

		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Replace: []config.PayloadReplaceRule{{
					Models: []config.PayloadModelRule{{Name: "*", Protocol: "antigravity"}},
					Target: config.PayloadReplaceTarget{Paths: []string{"sessionId"}},
					Replacements: []config.PayloadReplacement{{
						"pattern":     "^(.+)$",
						"replacement": "once-$1",
					}},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := newIssue7882Auth(t.Name(), srv.URL)
		res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-3-flash",
			Payload: []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected chunk error: %v", chunk.Err)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if len(leg2Bodies) != 2 {
			t.Fatalf("leg2 dial count = %d, want 2 (1 failed + 1 retry)", len(leg2Bodies))
		}
		sess0 := ojson.GetBytesNoCopy(leg2Bodies[0], "request.sessionId").String()
		if !strings.HasPrefix(sess0, "once-") || strings.HasPrefix(sess0, "once-once-") {
			t.Fatalf("leg2 request.sessionId = %q, want FinalizePayloadDoc replace applied exactly once", sess0)
		}
		if !bytes.Equal(leg2Bodies[0], leg2Bodies[1]) {
			t.Fatalf("retry of leg 2 did not reuse finalized bytes:\nfirst =%s\nsecond=%s", leg2Bodies[0], leg2Bodies[1])
		}
	})
}

func TestAntigravityContinuationNativeGeminiCompactLeg2Passthrough(t *testing.T) {
	var mu sync.Mutex
	var sentBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sentBody = bytes.Clone(body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"continued gemini"}]},"finishReason":"STOP"}]}}`+"\n\n")
	}))
	defer srv.Close()

	exec := NewAntigravityExecutor(&config.Config{})
	auth := newIssue7882Auth(t.Name(), srv.URL)
	res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3-flash",
		Payload: []byte(`{"continuationToken":"gemini-compact-tok-2","sessionId":"sess-gem-2","labels":{"trace":"compact-gem"},"toolConfig":{"functionCallingConfig":{"mode":"AUTO"}}}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
		Stream:         true,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	var out bytes.Buffer
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatalf("unexpected chunk error: %v", chunk.Err)
		}
		out.Write(chunk.Payload)
	}
	if !bytes.Contains(out.Bytes(), []byte("continued gemini")) {
		t.Fatalf("output missing continued gemini: %s", out.String())
	}
	mu.Lock()
	captured := sentBody
	mu.Unlock()
	if got := ojson.GetBytesNoCopy(captured, "request.continuationToken").String(); got != "gemini-compact-tok-2" {
		t.Fatalf("upstream request.continuationToken = %q, want gemini-compact-tok-2; body=%s", got, captured)
	}
	if got := ojson.GetBytesNoCopy(captured, "request.labels.trace").String(); got != "compact-gem" {
		t.Fatalf("upstream request.labels.trace = %q, want compact-gem; body=%s", got, captured)
	}
	if got := ojson.GetBytesNoCopy(captured, "request.toolConfig.functionCallingConfig.mode").String(); got != "AUTO" {
		t.Fatalf("upstream request.toolConfig mode = %q, want AUTO; body=%s", got, captured)
	}
	for _, omitted := range []string{"request.contents", "request.tools", "request.systemInstruction", "request.generationConfig"} {
		if ojson.GetBytesNoCopy(captured, omitted).Exists() {
			t.Fatalf("compact FormatGemini leg 2 synthesized omitted field %s: %s", omitted, captured)
		}
	}
}

func TestAntigravityContinuationEmptyLeg2AndMissingTokenErrors(t *testing.T) {
	t.Run("stream_empty_leg2_returns_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if ojson.GetBytesNoCopy(body, "request.continuationToken").String() == "" {
				_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial leg1"}]},"finishReason":"CONTINUATION","continuationToken":"empty-leg2-tok"}]}}`+"\n\n")
				return
			}
			// Leg 2 returns empty HTTP 200 SSE body.
		}))
		defer srv.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth(t.Name(), srv.URL)
		res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-3-flash",
			Payload: []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var gotErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				gotErr = chunk.Err
			}
		}
		if gotErr == nil {
			t.Fatal("expected zero-output/truncation error on empty leg 2, got nil")
		}
	})

	t.Run("claude_nonstream_empty_leg2_returns_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if ojson.GetBytesNoCopy(body, "request.continuationToken").String() == "" {
				_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial leg1"}]},"finishReason":"CONTINUATION","continuationToken":"empty-leg2-claude"}]}}`+"\n\n")
				return
			}
		}))
		defer srv.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth(t.Name(), srv.URL)
		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "claude-sonnet-4-6",
			Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatClaude,
			ResponseFormat: sdktranslator.FormatClaude,
		})
		if errExec == nil {
			t.Fatal("expected error on empty leg 2 in executeClaudeNonStream, got nil")
		}
	})

	t.Run("stream_missing_token_returns_protocol_error_not_max_tokens", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]},"finishReason":"CONTINUATION"}]}}`+"\n\n")
		}))
		defer srv.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth(t.Name(), srv.URL)
		res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-3-flash",
			Payload: []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"hi"}],"stream":true}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var gotErr error
		var out bytes.Buffer
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				gotErr = chunk.Err
			}
			out.Write(chunk.Payload)
		}
		if gotErr == nil || !strings.Contains(gotErr.Error(), "without continuationToken") {
			t.Fatalf("expected protocol error for missing continuationToken, got err=%v out=%s", gotErr, out.String())
		}
		if bytes.Contains(out.Bytes(), []byte(`"finish_reason":"length"`)) {
			t.Fatalf("must not synthesize MAX_TOKENS/length when continuationToken is missing: %s", out.String())
		}
	})

	t.Run("claude_nonstream_missing_token_returns_protocol_error_not_max_tokens", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]},"finishReason":"CONTINUATION"}]}}`+"\n\n")
		}))
		defer srv.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth(t.Name(), srv.URL)
		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "claude-sonnet-4-6",
			Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatClaude,
			ResponseFormat: sdktranslator.FormatClaude,
		})
		if errExec == nil || !strings.Contains(errExec.Error(), "without continuationToken") {
			t.Fatalf("expected protocol error for missing continuationToken, got %v", errExec)
		}
	})
}

func TestAntigravityContinuationNativePassthroughResumesAndCommitsReplayOnFinalLeg(t *testing.T) {
	const (
		model     = "gemini-3-pro"
		sessionID = "replay-native-cont-sess"
		token     = "native-replay-tok-1"
		sig1      = "sig-native-leg1-reasoning"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if ojson.GetBytesNoCopy(body, "request.continuationToken").String() == "" {
			_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"thinking leg1","thoughtSignature":"`+sig1+`"},{"text":"answer leg1 "}]},"finishReason":"CONTINUATION","continuationToken":"`+token+`"}]}}`+"\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"answer leg2"}]},"finishReason":"STOP"}]}}`+"\n\n")
	}))
	defer srv.Close()

	exec := NewAntigravityExecutor(&config.Config{})
	auth := newIssue7882Auth(t.Name(), srv.URL)
	auth.ID = "ag-native-replay-cont-auth"

	leg1Payload := []byte(`{"model":"` + model + `","request":{"sessionId":"` + sessionID + `","contents":[{"role":"user","parts":[{"text":"explain"}]}]}}`)
	reqOpts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
		Stream:         true,
	}

	// Compute expected replay scope key used by AntigravityExecutor.
	scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
	replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, model, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, reqOpts, leg1Payload)
	if !replayScope.valid() {
		t.Fatalf("expected valid replayScope for native FormatAntigravity request")
	}
	internalcache.DeleteAntigravityReasoningReplayItem(replayScope.modelName, replayScope.sessionKey)

	// Leg 1 ends with CONTINUATION: must NOT commit replay ledger yet.
	res1, err1 := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   model,
		Payload: leg1Payload,
	}, reqOpts)
	if err1 != nil {
		t.Fatalf("Leg 1 ExecuteStream() error = %v", err1)
	}
	for chunk := range res1.Chunks {
		if chunk.Err != nil {
			t.Fatalf("Leg 1 chunk error: %v", chunk.Err)
		}
	}
	if itemsAfterLeg1, found1 := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey); found1 && len(itemsAfterLeg1) != 0 {
		t.Fatalf("replay ledger committed prematurely on leg 1 CONTINUATION: got %d items", len(itemsAfterLeg1))
	}

	// Leg 2 carries continuationToken and ends with STOP: MUST resume accumulator and commit replay ledger.
	leg2Payload := []byte(`{"model":"` + model + `","request":{"sessionId":"` + sessionID + `","continuationToken":"` + token + `"}}`)
	res2, err2 := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   model,
		Payload: leg2Payload,
	}, reqOpts)
	if err2 != nil {
		t.Fatalf("Leg 2 ExecuteStream() error = %v", err2)
	}
	for chunk := range res2.Chunks {
		if chunk.Err != nil {
			t.Fatalf("Leg 2 chunk error: %v", chunk.Err)
		}
	}
	itemsAfterLeg2, found2 := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey)
	if !found2 || len(itemsAfterLeg2) == 0 {
		t.Fatal("expected replay ledger to commit combined replay items on final STOP leg, got 0 items")
	}
	joined := bytes.Join(itemsAfterLeg2, []byte("\n"))
	if !bytes.Contains(joined, []byte(sig1)) {
		t.Fatalf("committed replay items missing leg 1 thoughtSignature %q: %s", sig1, joined)
	}
}

func TestAntigravityContinuationNativeCompactFilterAbortsWithZeroUpstreamCalls(t *testing.T) {
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "*", Protocol: "antigravity"}},
				Params: []string{"continuationToken"},
			}},
		},
	}

	var upstreamCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	exec := NewAntigravityExecutor(cfg)
	auth := newIssue7882Auth(t.Name(), srv.URL)

	cases := []struct {
		name    string
		format  sdktranslator.Format
		payload []byte
		stream  bool
	}{
		{
			name:    "gemini_compact_stream",
			format:  sdktranslator.FormatGemini,
			payload: []byte(`{"continuationToken":"compact-filter-gem-stream","sessionId":"sess-filter-1"}`),
			stream:  true,
		},
		{
			name:    "antigravity_compact_stream",
			format:  sdktranslator.FormatAntigravity,
			payload: []byte(`{"model":"gemini-3-flash","request":{"continuationToken":"compact-filter-ag-stream","sessionId":"sess-filter-2"}}`),
			stream:  true,
		},
		{
			name:    "gemini_compact_unary",
			format:  sdktranslator.FormatGemini,
			payload: []byte(`{"continuationToken":"compact-filter-gem-unary","sessionId":"sess-filter-3"}`),
			stream:  false,
		},
		{
			name:    "antigravity_compact_unary",
			format:  sdktranslator.FormatAntigravity,
			payload: []byte(`{"model":"gemini-3-flash","request":{"continuationToken":"compact-filter-ag-unary","sessionId":"sess-filter-4"}}`),
			stream:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := cliproxyexecutor.Request{
				Model:   "gemini-3-flash",
				Payload: tc.payload,
			}
			opts := cliproxyexecutor.Options{
				SourceFormat:   tc.format,
				ResponseFormat: tc.format,
				Stream:         tc.stream,
			}
			var gotErr error
			if tc.stream {
				_, gotErr = exec.ExecuteStream(context.Background(), auth, req, opts)
			} else {
				_, gotErr = exec.Execute(context.Background(), auth, req, opts)
			}
			if gotErr == nil || !strings.Contains(gotErr.Error(), "continuationToken") {
				t.Fatalf("expected explicit error mentioning filtered continuationToken, got %v", gotErr)
			}
		})
	}

	if got := upstreamCalls.Load(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0 when compact continuationToken is filtered", got)
	}

	// Directly verify buildRequestForModelDoc does not restore the filtered continuationToken on doc.
	rawCompact := []byte(`{"model":"gemini-3-flash","request":{"sessionId":"sess-direct","continuationToken":"direct-filter-tok"}}`)
	doc := ojson.NewDoc(rawCompact)
	req := cliproxyexecutor.Request{Model: "gemini-3-flash", Payload: rawCompact}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}
	ctx := helps.WithPayloadFinalizer(context.Background(), helps.NewPayloadFinalizerWithSourceModels(cfg, exec.Identifier(), "gemini-3-flash", "antigravity", "request", rawCompact, req, opts, "gemini-3-flash"))
	_, _, errBuild := exec.buildRequestForModelDoc(ctx, auth, "ya29.test", cliproxyauth.AntigravityModelSelection{ID: "gemini-3-flash"}, doc, false, "", srv.URL)
	if errBuild == nil || !strings.Contains(errBuild.Error(), "continuationToken") {
		t.Fatalf("buildRequestForModelDoc() error = %v, want continuationToken filter error", errBuild)
	}
	if helps.HasAntigravityContinuationTokenDoc(doc) {
		t.Fatalf("filtered continuationToken must not be restored on doc: %s", doc.String())
	}
}

func TestAntigravityContinuationNativeEmptyTokenReturnsProtocolError(t *testing.T) {
	t.Run("native_stream_continuation_without_token_returns_502", func(t *testing.T) {
		const (
			model     = "gemini-3-flash"
			sessionID = "native-stream-empty-tok-sess"
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"plan","thoughtSignature":"sig-empty-stream"},{"text":"partial"}]},"finishReason":"CONTINUATION","continuationToken":""}]}}`+"\n\n")
		}))
		defer srv.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth(t.Name(), srv.URL)
		payload := []byte(`{"model":"` + model + `","request":{"sessionId":"` + sessionID + `","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		}
		scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
		replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, model, cliproxyexecutor.Request{Model: model, Payload: payload}, opts, payload)
		if replayScope.valid() {
			internalcache.DeleteAntigravityReasoningReplayItem(replayScope.modelName, replayScope.sessionKey)
		}

		res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: payload}, opts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var gotErr error
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				gotErr = chunk.Err
			}
		}
		if gotErr == nil || !strings.Contains(gotErr.Error(), "without continuationToken") {
			t.Fatalf("expected upstream protocol error for empty continuationToken in native stream, got %v", gotErr)
		}
		if se, ok := gotErr.(statusErr); !ok || se.code != http.StatusBadGateway {
			t.Fatalf("error = %T %v, want HTTP 502 statusErr", gotErr, gotErr)
		}
		if replayScope.valid() {
			if items, found := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey); found && len(items) > 0 {
				t.Fatalf("replay must not commit on invalid empty-token CONTINUATION stream; got %d items", len(items))
			}
		}
	})

	t.Run("native_unary_execute_continuation_without_token_returns_502", func(t *testing.T) {
		const (
			model     = "gemini-3-flash"
			sessionID = "native-unary-empty-tok-sess"
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"plan","thoughtSignature":"sig-empty-unary"},{"text":"partial"}]},"finishReason":"CONTINUATION","continuationToken":""}]}}`)
		}))
		defer srv.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth(t.Name(), srv.URL)
		payload := []byte(`{"model":"` + model + `","request":{"sessionId":"` + sessionID + `","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
		}
		scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
		replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, model, cliproxyexecutor.Request{Model: model, Payload: payload}, opts, payload)
		if replayScope.valid() {
			internalcache.DeleteAntigravityReasoningReplayItem(replayScope.modelName, replayScope.sessionKey)
		}

		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: payload}, opts)
		if errExec == nil || !strings.Contains(errExec.Error(), "without continuationToken") {
			t.Fatalf("expected upstream protocol error for empty continuationToken in native unary Execute, got %v", errExec)
		}
		if se, ok := errExec.(statusErr); !ok || se.code != http.StatusBadGateway {
			t.Fatalf("error = %T %v, want HTTP 502 statusErr", errExec, errExec)
		}
		if replayScope.valid() {
			if items, found := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey); found && len(items) > 0 {
				t.Fatalf("replay must not commit on invalid empty-token CONTINUATION unary response; got %d items", len(items))
			}
		}
	})
}

func TestAntigravityContinuationNativeStreamReplayHandoffTimingAndRetry(t *testing.T) {
	t.Run("leg2_arriving_before_leg1_eof_resumes_and_commits_cleanly", func(t *testing.T) {
		const (
			model     = "gemini-3-pro"
			sessionID = "replay-before-eof-sess"
			token     = "native-before-eof-tok-1"
			sig1      = "sig-leg1-before-eof"
		)
		releaseLeg1EOF := make(chan struct{})
		leg1HandlerWaiting := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if ojson.GetBytesNoCopy(body, "request.continuationToken").String() == "" {
				_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"thinking before eof","thoughtSignature":"`+sig1+`"},{"text":"leg1 part"}]},"finishReason":"CONTINUATION","continuationToken":"`+token+`"}]}}`+"\n\n")
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				close(leg1HandlerWaiting)
				<-releaseLeg1EOF
				return
			}
			_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"leg2 done"}]},"finishReason":"STOP"}]}}`+"\n\n")
		}))
		defer srv.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth(t.Name(), srv.URL)
		auth.ID = "ag-before-eof-auth"
		sigScope := antigravitySignatureOwnershipScope(auth)

		leg1Payload := []byte(`{"model":"` + model + `","request":{"sessionId":"` + sessionID + `","contents":[{"role":"user","parts":[{"text":"explain"}]}]}}`)
		reqOpts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		}
		scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
		replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, model, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, reqOpts, leg1Payload)
		if !replayScope.valid() {
			t.Fatal("expected valid replayScope")
		}
		internalcache.DeleteAntigravityReasoningReplayItem(replayScope.modelName, replayScope.sessionKey)

		res1, err1 := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, reqOpts)
		if err1 != nil {
			t.Fatalf("Leg 1 ExecuteStream() error = %v", err1)
		}

		// Read the continuationToken chunk from Leg 1 while Leg 1 upstream is STILL blocked before EOF.
		<-leg1HandlerWaiting
		chunk1, okChunk := <-res1.Chunks
		if !okChunk || chunk1.Err != nil || !bytes.Contains(chunk1.Payload, []byte(token)) {
			close(releaseLeg1EOF)
			t.Fatalf("expected Leg 1 continuationToken chunk before EOF, got ok=%v err=%v payload=%s", okChunk, chunk1.Err, chunk1.Payload)
		}

		// Immediately fire Leg 2 while Leg 1 has NOT reached EOF yet.
		leg2Payload := []byte(`{"model":"` + model + `","request":{"sessionId":"` + sessionID + `","continuationToken":"` + token + `"}}`)
		res2, err2 := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, reqOpts)
		if err2 != nil {
			close(releaseLeg1EOF)
			t.Fatalf("Leg 2 ExecuteStream() error = %v", err2)
		}
		for chunk := range res2.Chunks {
			if chunk.Err != nil {
				close(releaseLeg1EOF)
				t.Fatalf("Leg 2 chunk error: %v", chunk.Err)
			}
		}

		// Replay must already be committed with Leg 1's thoughtSignature even before Leg 1 EOF.
		items, found := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey)
		if !found || len(items) == 0 || !bytes.Contains(bytes.Join(items, []byte("\n")), []byte(sig1)) {
			close(releaseLeg1EOF)
			t.Fatalf("expected committed replay containing %q before leg 1 EOF, got found=%v items=%q", sig1, found, items)
		}
		if pending := peekAntigravityPendingContinuationReplay(sigScope, token); pending != nil {
			close(releaseLeg1EOF)
			t.Fatal("expected pending continuation replay entry to be deleted after terminal Leg 2 commit")
		}

		// Now release Leg 1 EOF and drain Leg 1 cleanly; EOF must NOT re-insert a zombie pending entry.
		close(releaseLeg1EOF)
		for chunk := range res1.Chunks {
			if chunk.Err != nil {
				t.Fatalf("Leg 1 trailing chunk error: %v", chunk.Err)
			}
		}
		if pending := peekAntigravityPendingContinuationReplay(sigScope, token); pending != nil {
			t.Fatal("Leg 1 EOF must not re-insert an already-committed continuation replay entry")
		}
	})

	t.Run("leg2_error_preserves_pending_replay_and_retry_commits", func(t *testing.T) {
		const (
			model     = "gemini-3-pro"
			sessionID = "replay-retry-sess"
			token     = "native-retry-tok-1"
			sig1      = "sig-leg1-retry-resilient"
		)
		var leg2Attempt atomic.Int32
		leg2FailedNotified := make(chan struct{})
		allowLeg2Retry := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if ojson.GetBytesNoCopy(body, "request.continuationToken").String() == "" {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"thinking retry","thoughtSignature":"`+sig1+`"},{"text":"leg1"}]},"finishReason":"CONTINUATION","continuationToken":"`+token+`"}]}}`+"\n\n")
				return
			}
			n := leg2Attempt.Add(1)
			if n == 1 {
				// Succeed HTTP 200 so peek runs, emit partial text, then fail mid-stream with non-retryable in-band 400 error.
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial-failed"}]}}]}}`+"\n\n")
				_, _ = io.WriteString(w, "data: "+`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"transient leg2 failure"}}`+"\n\n")
				close(leg2FailedNotified)
				return
			}
			<-allowLeg2Retry
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"leg2 retry ok"}]},"finishReason":"STOP"}]}}`+"\n\n")
		}))
		defer srv.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth(t.Name(), srv.URL)
		auth.ID = "ag-retry-replay-auth"
		sigScope := antigravitySignatureOwnershipScope(auth)

		leg1Payload := []byte(`{"model":"` + model + `","request":{"sessionId":"` + sessionID + `","contents":[{"role":"user","parts":[{"text":"explain"}]}]}}`)
		reqOpts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		}
		scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
		replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, model, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, reqOpts, leg1Payload)
		if !replayScope.valid() {
			t.Fatal("expected valid replayScope")
		}
		internalcache.DeleteAntigravityReasoningReplayItem(replayScope.modelName, replayScope.sessionKey)

		res1, err1 := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, reqOpts)
		if err1 != nil {
			t.Fatalf("Leg 1 ExecuteStream() error = %v", err1)
		}
		for chunk := range res1.Chunks {
			if chunk.Err != nil {
				t.Fatalf("Leg 1 chunk error: %v", chunk.Err)
			}
		}

		// Leg 2 attempt 1 fails mid-stream AFTER peeking the pending replay state.
		leg2Payload := []byte(`{"model":"` + model + `","request":{"sessionId":"` + sessionID + `","continuationToken":"` + token + `"}}`)
		res2Fail, err2Fail := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, reqOpts)
		if err2Fail != nil {
			t.Fatalf("Leg 2 attempt 1 ExecuteStream() dial error = %v", err2Fail)
		}
		var streamErr error
		for chunk := range res2Fail.Chunks {
			if chunk.Err != nil {
				streamErr = chunk.Err
			}
		}
		<-leg2FailedNotified
		if streamErr == nil {
			t.Fatal("expected mid-stream error on Leg 2 attempt 1, got nil")
		}
		if items, found := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey); found && len(items) > 0 {
			t.Fatalf("replay must not commit on failed Leg 2 attempt; got %d items", len(items))
		}
		if pending := peekAntigravityPendingContinuationReplay(sigScope, token); pending == nil {
			t.Fatal("expected pending continuation replay state to remain intact after Leg 2 failure")
		}

		// Client retries Leg 2 with the exact same continuationToken and succeeds.
		close(allowLeg2Retry)
		res2Retry, err2Retry := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, reqOpts)
		if err2Retry != nil {
			t.Fatalf("Leg 2 retry ExecuteStream() error = %v", err2Retry)
		}
		for chunk := range res2Retry.Chunks {
			if chunk.Err != nil {
				t.Fatalf("Leg 2 retry chunk error: %v", chunk.Err)
			}
		}

		items, found := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey)
		if !found || len(items) == 0 || !bytes.Contains(bytes.Join(items, []byte("\n")), []byte(sig1)) {
			t.Fatalf("expected Leg 2 retry to commit replay containing %q, got found=%v items=%q", sig1, found, items)
		}
		if pending := peekAntigravityPendingContinuationReplay(sigScope, token); pending != nil {
			t.Fatal("expected pending continuation replay entry to be deleted after successful retry commit")
		}
	})
}

func TestAntigravityContinuationNativeUnaryExecuteReplayHandoff(t *testing.T) {
	const (
		model     = "gemini-3-flash"
		sessionID = "replay-native-unary-sess"
		token     = "native-unary-replay-tok-1"
		sig1      = "sig-native-unary-leg1"
	)
	var leg2Attempt atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if ojson.GetBytesNoCopy(body, "request.continuationToken").String() == "" {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"unary thinking","thoughtSignature":"`+sig1+`"},{"text":"unary leg1 "}]},"finishReason":"CONTINUATION","continuationToken":"`+token+`"}]}}`)
			return
		}
		if leg2Attempt.Add(1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"retryable client replay test"}}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"unary leg2"}]},"finishReason":"STOP"}]}}`)
	}))
	defer srv.Close()

	exec := NewAntigravityExecutor(&config.Config{})
	auth := newIssue7882Auth(t.Name(), srv.URL)
	auth.ID = "ag-native-unary-replay-auth"
	sigScope := antigravitySignatureOwnershipScope(auth)

	leg1Payload := []byte(`{"model":"` + model + `","request":{"sessionId":"` + sessionID + `","contents":[{"role":"user","parts":[{"text":"explain unary"}]}]}}`)
	reqOpts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
	}
	scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
	replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, model, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, reqOpts, leg1Payload)
	if !replayScope.valid() {
		t.Fatal("expected valid replayScope for native unary FormatAntigravity request")
	}
	internalcache.DeleteAntigravityReasoningReplayItem(replayScope.modelName, replayScope.sessionKey)

	// Leg 1: CONTINUATION saves pending replay state and does NOT commit prematurely.
	resp1, err1 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, reqOpts)
	if err1 != nil {
		t.Fatalf("Leg 1 Execute() error = %v", err1)
	}
	if !bytes.Contains(resp1.Payload, []byte(token)) {
		t.Fatalf("Leg 1 Execute() response missing continuationToken %q: %s", token, resp1.Payload)
	}
	if items, found := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey); found && len(items) > 0 {
		t.Fatalf("unary Leg 1 CONTINUATION committed replay prematurely: %d items", len(items))
	}
	if pending := peekAntigravityPendingContinuationReplay(sigScope, token); pending == nil {
		t.Fatal("expected unary Leg 1 CONTINUATION to store pending replay state")
	}

	// Leg 2 attempt 1 fails: pending replay must remain intact.
	leg2Payload := []byte(`{"model":"` + model + `","request":{"sessionId":"` + sessionID + `","continuationToken":"` + token + `"}}`)
	if _, errFail := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, reqOpts); errFail == nil {
		t.Fatal("expected Leg 2 attempt 1 Execute() error, got nil")
	}
	if pending := peekAntigravityPendingContinuationReplay(sigScope, token); pending == nil {
		t.Fatal("expected pending replay state to survive failed unary Leg 2 attempt")
	}

	// Leg 2 retry succeeds with STOP: resumes and commits accumulated replay, then cleans up pending token.
	resp2, err2 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, reqOpts)
	if err2 != nil {
		t.Fatalf("Leg 2 retry Execute() error = %v", err2)
	}
	if !bytes.Contains(resp2.Payload, []byte("unary leg2")) {
		t.Fatalf("Leg 2 retry response missing text: %s", resp2.Payload)
	}
	items, found := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey)
	if !found || len(items) == 0 || !bytes.Contains(bytes.Join(items, []byte("\n")), []byte(sig1)) {
		t.Fatalf("expected unary Leg 2 STOP to commit replay containing %q, got found=%v items=%q", sig1, found, items)
	}
	if pending := peekAntigravityPendingContinuationReplay(sigScope, token); pending != nil {
		t.Fatal("expected pending continuation replay entry to be deleted after unary terminal commit")
	}
}

func TestAntigravityBuildRequestForModelDocSkipsUnfinalizedSnapshot(t *testing.T) {
	exec := NewAntigravityExecutor(&config.Config{})
	auth := newIssue7882Auth(t.Name(), "https://example.invalid")
	selection := cliproxyauth.AntigravityModelSelection{ID: "gemini-3-flash"}

	docUnary := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	_, finalUnary, unfinalizedUnary, errUnary := exec.buildRequestForModelDocInternal(context.Background(), auth, "ya29.tok", selection, docUnary, false, "", "https://example.invalid", false)
	if errUnary != nil {
		t.Fatalf("buildRequestForModelDocInternal(capture=false) error = %v", errUnary)
	}
	if len(finalUnary) == 0 {
		t.Fatal("expected non-empty final payload when captureUnfinalizedBase=false")
	}
	if unfinalizedUnary != nil {
		t.Fatalf("expected nil unfinalizedBase on ordinary unary request, got %d bytes", len(unfinalizedUnary))
	}

	docAuto := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	_, finalAuto, unfinalizedAuto, errAuto := exec.buildRequestForModelDocWithBase(context.Background(), auth, "ya29.tok", selection, docAuto, true, "", "https://example.invalid")
	if errAuto != nil {
		t.Fatalf("buildRequestForModelDocWithBase() error = %v", errAuto)
	}
	if len(finalAuto) == 0 || len(unfinalizedAuto) == 0 {
		t.Fatalf("expected both final (%d) and unfinalized (%d) payloads when captureUnfinalizedBase=true", len(finalAuto), len(unfinalizedAuto))
	}
}

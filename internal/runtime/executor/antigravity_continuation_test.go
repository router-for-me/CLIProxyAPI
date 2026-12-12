package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityContinuationDocPreservesConversationAndRefreshesRequestID(t *testing.T) {
	if helps.AntigravityMaxContinuationLegs != 32 {
		t.Fatalf("AntigravityMaxContinuationLegs = %d, want 32", helps.AntigravityMaxContinuationLegs)
	}
	if helps.AntigravityMaxContinuationRetriesPerLeg != 3 {
		t.Fatalf("AntigravityMaxContinuationRetriesPerLeg = %d, want 3", helps.AntigravityMaxContinuationRetriesPerLeg)
	}
	if helps.AntigravityContinuationInitialBackoff != 100*time.Millisecond {
		t.Fatalf("AntigravityContinuationInitialBackoff = %s, want 100ms", helps.AntigravityContinuationInitialBackoff)
	}
	if helps.AntigravityContinuationMaxRetryBackoff != 5*time.Second {
		t.Fatalf("AntigravityContinuationMaxRetryBackoff = %s, want 5s", helps.AntigravityContinuationMaxRetryBackoff)
	}
	if helps.AntigravityContinuationMaxErrorResumeDelay != 60*time.Second {
		t.Fatalf("AntigravityContinuationMaxErrorResumeDelay = %s, want 60s", helps.AntigravityContinuationMaxErrorResumeDelay)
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
		"requestId": "agent/casc-1/1700000000000/traj-1/3",
		"userAgent": "antigravity",
		"requestType": "agent",
		"enabledCreditTypes": ["GOOGLE_ONE_AI"],
		"request": {
			"contents": [{"role": "user", "parts": [{"text": "write a long story"}]}],
			"tools": [{"functionDeclarations": [{"name": "read_file"}]}],
			"systemInstruction": {"role": "user", "parts": [{"text": "system"}]},
			"generationConfig": {"maxOutputTokens": 4096, "thinkingConfig": {"includeThoughts": true}},
			"continuationToken": "stale-token",
			"continuation_token": "stale-snake-token",
			"labels": {"cascade_id": "casc-1", "model_enum": "MODEL_PLACEHOLDER_M667", "request_id": "traj-1-0"},
			"sessionId": "sess-1",
			"toolConfig": {"functionCallingConfig": {"mode": "VALIDATED"}}
		}
	}`)
	baseDoc := ojson.NewDoc(raw)
	contDoc := helps.BuildAntigravityContinuationDoc(baseDoc, "next-token-base64==")
	contDoc3 := helps.BuildAntigravityContinuationDoc(baseDoc, "third-token-base64==")

	// Base doc must remain untouched (cloned cleanly).
	if !baseDoc.Get("request.contents").Exists() {
		t.Fatal("baseDoc was mutated: request.contents removed")
	}
	if got := baseDoc.Get("request.continuationToken").String(); got != "stale-token" {
		t.Fatalf("baseDoc continuationToken = %q, want stale-token", got)
	}

	// Hub 2.36.0 cloneCCPARequestWithContinuationToken (0x14256fd80) keeps
	// contents, tools, systemInstruction, and generationConfig intact on wire,
	// deleting only snake_case continuation_token and replacing continuationToken.
	for _, keptPath := range []string{
		"request.contents",
		"request.tools",
		"request.systemInstruction",
		"request.generationConfig",
	} {
		if !contDoc.Get(keptPath).Exists() {
			t.Fatalf("continuation doc dropped %s: %s", keptPath, contDoc.String())
		}
	}
	if contDoc.Get("request.continuation_token").Exists() {
		t.Fatalf("continuation doc still contains snake_case continuation_token: %s", contDoc.String())
	}

	// Verify new continuationToken is set and outer requestId is refreshed cleanly
	// in 5-segment format with unique values across consecutive legs.
	if got := contDoc.Get("request.continuationToken").String(); got != "next-token-base64==" {
		t.Fatalf("request.continuationToken = %q, want next-token-base64==", got)
	}
	leg2ReqID := contDoc.Get("requestId").String()
	leg3ReqID := contDoc3.Get("requestId").String()
	if leg2ReqID == "" || leg2ReqID == "agent/casc-1/1700000000000/traj-1/3" {
		t.Fatalf("leg 2 requestId = %q, want refreshed distinct 5-segment requestId", leg2ReqID)
	}
	if !strings.HasPrefix(leg2ReqID, "agent/casc-1/1700000000000/traj-1/") || len(strings.Split(leg2ReqID, "/")) != 5 {
		t.Fatalf("leg 2 requestId = %q, want 5-segment agent/casc-1/1700000000000/traj-1/<step>", leg2ReqID)
	}
	if leg3ReqID == leg2ReqID || !strings.HasPrefix(leg3ReqID, "agent/casc-1/1700000000000/traj-1/") {
		t.Fatalf("leg 3 requestId = %q, want distinct refreshed 5-segment requestId != %q", leg3ReqID, leg2ReqID)
	}

	// Verify all envelope, conversation, and label fields are preserved.
	checks := map[string]string{
		"project":                         "proj-123",
		"model":                           "gemini-4-carbon-high",
		"userAgent":                       "antigravity",
		"requestType":                     "agent",
		"enabledCreditTypes.0":            "GOOGLE_ONE_AI",
		"request.contents.0.parts.0.text": "write a long story",
		"request.tools.0.functionDeclarations.0.name":   "read_file",
		"request.systemInstruction.parts.0.text":        "system",
		"request.generationConfig.maxOutputTokens":      "4096",
		"request.labels.cascade_id":                     "casc-1",
		"request.labels.model_enum":                     "MODEL_PLACEHOLDER_M667",
		"request.labels.request_id":                     "traj-1-0",
		"request.sessionId":                             "sess-1",
		"request.toolConfig.functionCallingConfig.mode": "VALIDATED",
	}
	for path, want := range checks {
		if got := contDoc.Get(path).String(); got != want {
			t.Fatalf("continuation doc %s = %q, want %q", path, got, want)
		}
	}

	// Verify 2-segment requestId refreshes to a distinct <type>/<uuid> value.
	twoSegBase := ojson.NewDocString(`{"requestId":"agent/req-1","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	twoSegCont := helps.BuildAntigravityContinuationDoc(twoSegBase, "tok-two-seg")
	if got := twoSegCont.Get("requestId").String(); got == "agent/req-1" || !strings.HasPrefix(got, "agent/") {
		t.Fatalf("2-segment refreshed requestId = %q, want agent/<new-id> != agent/req-1", got)
	}

	// Verify flat top-level document handling preserves contents/tools/systemInstruction/generationConfig
	// and does not synthesize a requestId when absent.
	flatBase := ojson.NewDocString(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{}],"systemInstruction":{"parts":[{"text":"sys"}]},"generationConfig":{"maxOutputTokens":100},"continuation_token":"old","sessionId":"flat-sess","toolConfig":{"functionCallingConfig":{"mode":"AUTO"}}}`)
	flatCont := helps.BuildAntigravityContinuationDoc(flatBase, "flat-tok-2")
	for _, keptPath := range []string{"contents", "tools", "systemInstruction", "generationConfig"} {
		if !flatCont.Get(keptPath).Exists() {
			t.Fatalf("flat continuation doc dropped %s: %s", keptPath, flatCont.String())
		}
	}
	if flatCont.Get("continuation_token").Exists() {
		t.Fatalf("flat continuation doc still contains continuation_token: %s", flatCont.String())
	}
	if flatCont.Get("requestId").Exists() {
		t.Fatalf("flat continuation doc synthesized unexpected requestId: %s", flatCont.String())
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
				// Leg 2 retry: succeeds with CONTINUATION (omits promptTokenCount to preserve leg 1 prompt tokens)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"world \"}]},\"finishReason\":\"CONTINUATION\",\"continuationToken\":\"tok-leg-3\"}],\"usageMetadata\":{\"candidatesTokenCount\":15,\"thoughtsTokenCount\":3,\"totalTokenCount\":18},\"modelVersion\":\"gemini-3.7-flash\",\"responseId\":\"resp-cont-1\"}}\n\n")
			case 4:
				// Leg 3: still verify replay not committed before STOP, then emit final STOP
				if items, ok := internalcache.GetAntigravityReasoningReplayItems(model, replayKey); ok && len(items) > 0 {
					mu.Lock()
					replayFoundDuringLeg3 = true
					mu.Unlock()
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"done!\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"candidatesTokenCount\":20,\"thoughtsTokenCount\":2,\"totalTokenCount\":22},\"modelVersion\":\"gemini-3.7-flash\",\"responseId\":\"resp-cont-1\"}}\n\n")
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
		if len(*sleeps) != 1 || (*sleeps)[0] < 50*time.Millisecond || (*sleeps)[0] > 100*time.Millisecond {
			t.Fatalf("sleeps = %v, want 1 jittered backoff in [50ms, 100ms]", *sleeps)
		}
		// All 4 requests must use the exact same Authorization header (same bound auth).
		for i, hdr := range seenAuthHeaders {
			if hdr != seenAuthHeaders[0] || hdr == "" {
				t.Fatalf("request %d Authorization = %q, want %q", i+1, hdr, seenAuthHeaders[0])
			}
		}
		// Leg 2 initial and Leg 2 retry must carry identical body with tok-leg-2,
		// preserving leg-1 conversation fields and using a fresh leg requestId.
		if !bytes.Equal(seenBodies[1], seenBodies[2]) {
			t.Fatalf("leg 2 retry body differed from leg 2 initial body:\nleg2=%s\nretry=%s", seenBodies[1], seenBodies[2])
		}
		leg1ReqID := ojson.GetBytesNoCopy(seenBodies[0], "requestId").String()
		leg2ReqID := ojson.GetBytesNoCopy(seenBodies[1], "requestId").String()
		leg3ReqID := ojson.GetBytesNoCopy(seenBodies[3], "requestId").String()
		if leg2ReqID == "" || leg2ReqID == leg1ReqID {
			t.Fatalf("leg 2 requestId = %q, want refreshed distinct id != leg-1 %q", leg2ReqID, leg1ReqID)
		}
		if leg3ReqID == "" || leg3ReqID == leg1ReqID || leg3ReqID == leg2ReqID {
			t.Fatalf("leg 3 requestId = %q, want refreshed distinct id != leg-1 %q and leg-2 %q", leg3ReqID, leg1ReqID, leg2ReqID)
		}
		for idx, wantTok := range map[int]string{1: "tok-leg-2", 2: "tok-leg-2", 3: "tok-leg-3"} {
			b := seenBodies[idx]
			if got := ojson.GetBytesNoCopy(b, "request.continuationToken").String(); got != wantTok {
				t.Fatalf("req[%d] request.continuationToken = %q, want %q", idx, got, wantTok)
			}
			if !ojson.GetBytesNoCopy(b, "request.contents").Exists() {
				t.Fatalf("req[%d] must preserve request.contents on Hub 2.36.0 wire, got: %s", idx, b)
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
		// Leg 2 keeps conversation fields intact and runs FinalizePayloadDoc as final semantic barrier.
		if got := ojson.GetBytesNoCopy(seenBodies[1], "request.labels.custom_rule").String(); got != "keep-me" {
			t.Fatalf("leg 2 custom_rule = %q, want keep-me", got)
		}
		if got := ojson.GetBytesNoCopy(seenBodies[1], "request.generationConfig.temperature").Float(); got != 0.25 {
			t.Fatalf("leg 2 FinalizePayloadDoc override temperature = %v, want 0.25", got)
		}
		if !ojson.GetBytesNoCopy(seenBodies[1], "request.contents").Exists() {
			t.Fatalf("leg 2 must preserve request.contents: %s", seenBodies[1])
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
			_, _ = io.WriteString(w, "data: {\"response\":{\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"second half.\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"candidatesTokenCount\":18,\"totalTokenCount\":18},\"modelVersion\":\"claude-sonnet-4-6\",\"responseId\":\"resp-ns-1\"}}\n\n")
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
	if len(*sleeps) != 1 || (*sleeps)[0] < 50*time.Millisecond || (*sleeps)[0] > 100*time.Millisecond {
		t.Fatalf("sleeps = %v, want 1 jittered backoff in [50ms, 100ms]", *sleeps)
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
	// Leg 2 body must preserve conversation fields, refresh requestId, and include claude-tok-2.
	if got := ojson.GetBytesNoCopy(seenBodies[1], "request.continuationToken").String(); got != "claude-tok-2" {
		t.Fatalf("leg 2 continuationToken = %q, want claude-tok-2", got)
	}
	if !ojson.GetBytesNoCopy(seenBodies[1], "request.contents").Exists() {
		t.Fatalf("leg 2 must preserve request.contents, got: %s", seenBodies[1])
	}
	if !ojson.GetBytesNoCopy(seenBodies[1], "request.generationConfig").Exists() {
		t.Fatalf("leg 2 must preserve request.generationConfig, got: %s", seenBodies[1])
	}
	if ojson.GetBytesNoCopy(seenBodies[1], "requestId").String() == ojson.GetBytesNoCopy(seenBodies[0], "requestId").String() {
		t.Fatalf("leg 2 requestId = %q, want refreshed distinct id", ojson.GetBytesNoCopy(seenBodies[1], "requestId").String())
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

	leg1Payload := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"explain"}]}`)
	leg1Opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatAntigravity,
		Stream:         true,
		Headers:        http.Header{"Session-Id": {sessionID}},
	}
	leg2Opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
		Stream:         true,
	}

	// Compute expected replay scope key used by AntigravityExecutor.
	scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
	replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, model, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, leg1Opts, leg1Payload)
	if !replayScope.valid() {
		t.Fatalf("expected valid replayScope for asymmetric request with native FormatAntigravity response")
	}
	internalcache.DeleteAntigravityReasoningReplayItem(replayScope.modelName, replayScope.sessionKey)

	// Leg 1 ends with CONTINUATION: must NOT commit replay ledger yet.
	res1, err1 := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   model,
		Payload: leg1Payload,
	}, leg1Opts)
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
	}, leg2Opts)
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

		leg1Payload := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"explain"}]}`)
		leg1Opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
			Headers:        http.Header{"Session-Id": {sessionID}},
		}
		leg2Opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		}
		scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
		replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, model, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, leg1Opts, leg1Payload)
		if !replayScope.valid() {
			t.Fatal("expected valid replayScope")
		}
		internalcache.DeleteAntigravityReasoningReplayItem(replayScope.modelName, replayScope.sessionKey)

		res1, err1 := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, leg1Opts)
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
		res2, err2 := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, leg2Opts)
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

		leg1Payload := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"explain"}]}`)
		leg1Opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
			Headers:        http.Header{"Session-Id": {sessionID}},
		}
		leg2Opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         true,
		}
		scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
		replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, model, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, leg1Opts, leg1Payload)
		if !replayScope.valid() {
			t.Fatal("expected valid replayScope")
		}
		internalcache.DeleteAntigravityReasoningReplayItem(replayScope.modelName, replayScope.sessionKey)

		res1, err1 := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, leg1Opts)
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
		res2Fail, err2Fail := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, leg2Opts)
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
		res2Retry, err2Retry := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, leg2Opts)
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

	leg1Payload := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"explain unary"}]}`)
	leg1Opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatAntigravity,
		Headers:        http.Header{"Session-Id": {sessionID}},
	}
	leg2Opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
	}
	scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
	replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, model, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, leg1Opts, leg1Payload)
	if !replayScope.valid() {
		t.Fatal("expected valid replayScope for asymmetric unary request with native FormatAntigravity response")
	}
	internalcache.DeleteAntigravityReasoningReplayItem(replayScope.modelName, replayScope.sessionKey)

	// Leg 1: CONTINUATION saves pending replay state and does NOT commit prematurely.
	resp1, err1 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, leg1Opts)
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
	if _, errFail := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, leg2Opts); errFail == nil {
		t.Fatal("expected Leg 2 attempt 1 Execute() error, got nil")
	}
	if pending := peekAntigravityPendingContinuationReplay(sigScope, token); pending == nil {
		t.Fatal("expected pending replay state to survive failed unary Leg 2 attempt")
	}

	// Leg 2 retry succeeds with STOP: resumes and commits accumulated replay, then cleans up pending token.
	resp2, err2 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, leg2Opts)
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

func TestAntigravityStreamScannerBufferIs256MiB(t *testing.T) {
	const want = 256 * 1024 * 1024
	if helps.StreamScannerBuffer != want {
		t.Fatalf("helps.StreamScannerBuffer = %d, want %d (256 MiB)", helps.StreamScannerBuffer, want)
	}
	if streamScannerBuffer != want {
		t.Fatalf("streamScannerBuffer = %d, want %d (256 MiB)", streamScannerBuffer, want)
	}
}

func TestAntigravityContinuationRetryBackoffAnd60sGuard(t *testing.T) {
	t.Run("backoff_capped_at_5s_with_half_interval_jitter_and_honors_retry_info_floor", func(t *testing.T) {
		restoreFull := helps.SetAntigravityContinuationJitterFactorForTest(func() float64 { return 1.0 })
		if got := helps.AntigravityContinuationRetryBackoff(0, nil); got != 100*time.Millisecond {
			restoreFull()
			t.Fatalf("attempt 0 (factor=1.0) backoff = %s, want 100ms", got)
		}
		if got := helps.AntigravityContinuationRetryBackoff(1, nil); got != 200*time.Millisecond {
			restoreFull()
			t.Fatalf("attempt 1 (factor=1.0) backoff = %s, want 200ms", got)
		}
		if got := helps.AntigravityContinuationRetryBackoff(2, nil); got != 400*time.Millisecond {
			restoreFull()
			t.Fatalf("attempt 2 (factor=1.0) backoff = %s, want 400ms", got)
		}
		if got := helps.AntigravityContinuationRetryBackoff(10, nil); got != 5*time.Second {
			restoreFull()
			t.Fatalf("attempt 10 (factor=1.0) backoff = %s, want 5s cap", got)
		}
		if got := helps.AntigravityContinuationRetryBackoff(100, nil); got != 5*time.Second {
			restoreFull()
			t.Fatalf("attempt 100 (factor=1.0) backoff = %s, want 5s cap without overflow", got)
		}

		hintFloor := 12 * time.Second
		if got := helps.AntigravityContinuationRetryBackoff(0, &hintFloor); got != 12*time.Second {
			restoreFull()
			t.Fatalf("attempt 0 with 12s RetryInfo floor = %s, want 12s", got)
		}
		hintOverCap := 90 * time.Second
		if got := helps.AntigravityContinuationRetryBackoff(0, &hintOverCap); got != 100*time.Millisecond {
			restoreFull()
			t.Fatalf("attempt 0 with 90s (>60s) hint = %s, want 100ms", got)
		}
		restoreFull()

		restoreLow := helps.SetAntigravityContinuationJitterFactorForTest(func() float64 { return 0.0 })
		if got := helps.AntigravityContinuationRetryBackoff(0, nil); got != 50*time.Millisecond {
			restoreLow()
			t.Fatalf("attempt 0 (factor=0.0) backoff = %s, want 50ms", got)
		}
		if got := helps.AntigravityContinuationRetryBackoff(10, nil); got != 2500*time.Millisecond {
			restoreLow()
			t.Fatalf("attempt 10 (factor=0.0) backoff = %s, want 2.5s (0.5x of 5s cap)", got)
		}
		restoreLow()

		restoreMid := helps.SetAntigravityContinuationJitterFactorForTest(func() float64 { return 0.5 })
		if got := helps.AntigravityContinuationRetryBackoff(0, nil); got != 75*time.Millisecond {
			restoreMid()
			t.Fatalf("attempt 0 (factor=0.5) backoff = %s, want 75ms", got)
		}
		restoreMid()

		for i := 0; i < 32; i++ {
			got := helps.AntigravityContinuationRetryBackoff(10, nil)
			if got < 2500*time.Millisecond || got > 5*time.Second {
				t.Fatalf("live jittered attempt 10 backoff = %s, want within [2.5s, 5s]", got)
			}
		}
	})

	t.Run("shouldAntigravityContinuationLegRetry_enforces_60s_last_retryinfo_and_429_floor_separation", func(t *testing.T) {
		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth(t.Name(), "https://example.invalid")

		// 503 with 60s retryDelay is allowed; 61s is rejected.
		ok60, delay60 := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusServiceUnavailable, nil, []byte(`{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"60s"}]}}`))
		if !ok60 || delay60 == nil || *delay60 != 60*time.Second {
			t.Fatalf("503 with 60s delay = (%v, %v), want (true, 60s)", ok60, delay60)
		}
		ok61, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusServiceUnavailable, nil, []byte(`{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"61s"}]}}`))
		if ok61 {
			t.Fatal("503 with 61s delay must be rejected by 60s continuation error-resume ceiling")
		}

		// Multiple RetryInfo entries on 503: LAST entry wins for the non-429 floor,
		// while ceiling check still rejects if ANY entry exceeds 60s.
		okMulti, delayMulti := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusServiceUnavailable, nil, []byte(`{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"12s"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"3s"}]}}`))
		if !okMulti || delayMulti == nil || *delayMulti != 3*time.Second {
			t.Fatalf("503 with [12s, 3s] RetryInfo = (%v, %v), want (true, 3s) (last wins)", okMulti, delayMulti)
		}
		okMultiOver, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusServiceUnavailable, nil, []byte(`{"error":{"code":503,"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"61s"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"3s"}]}}`))
		if okMultiOver {
			t.Fatal("503 with [61s, 3s] RetryInfo must still be rejected by 60s ceiling across all signals")
		}

		// Ordinary 429 quota / RATE_LIMIT_EXCEEDED with tiny 1s delay MUST NOT resume continuation,
		// even when error.message happens to mention TPU_EXECUTE_ERROR.
		for _, body := range []string{
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1s"}]}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1s"}]}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"TPU_EXECUTE_ERROR occurred while checking quota","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"TPU_EXECUTE_ERROR","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED"}]}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"Resource has been exhausted","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"1s"}]}}`,
		} {
			if retryable, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusTooManyRequests, nil, []byte(body)); retryable {
				t.Fatalf("ordinary 429 must NOT resume continuation, body=%s", body)
			}
			if !antigravityContinuationReadErrorRetryBlocked(http.StatusTooManyRequests, nil, []byte(body)) {
				t.Fatalf("ordinary 429 read-error retry must be blocked, body=%s", body)
			}
		}

		// 429 without an explicit non-capacity ErrorInfo reason, or with an exact
		// decoded transient TPU ErrorInfo reason (including JSON \uXXXX escapes and
		// truncated ErrorInfo carrying unrelated nested metadata.reason), remains
		// retryable with a nil non-429 floor.
		for _, body := range []string{
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"TPU_EXECUTE_ERROR"}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR"}]}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_\u0045RROR"}]}}`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"PREFILL_QUEUE_OVERLOADED"}]}}`,
			`[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR"}],"message":"partial`,
			`[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR","metadata":{"reason":"backend_restart","tail":"cut`,
			`{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_\u0045RROR","metadata":{"reason":"backend_restart","tail":"cut`,
		} {
			okTPU429, delayTPU429 := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusTooManyRequests, nil, []byte(body))
			if !okTPU429 || delayTPU429 != nil {
				t.Fatalf("429 transient TPU body = (%v, %v), want (true, nil); body=%s", okTPU429, delayTPU429, body)
			}
			if antigravityContinuationReadErrorRetryBlocked(http.StatusTooManyRequests, nil, []byte(body)) {
				t.Fatalf("429 transient TPU read-error retry must NOT be blocked; body=%s", body)
			}
		}

		// Non-exact/unknown ErrorInfo reasons (even when containing a TPU substring),
		// unclosed direct ErrorInfo.reason strings truncated before closing quote,
		// and truncated partial JSON arrays/objects carrying QUOTA_EXHAUSTED must NOT
		// fall through to a TPU text mention in message/metadata.
		for _, body := range []string{
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR_QUOTA_EXHAUSTED"}]}}`,
			`[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR_QUOTA_EXHAUSTED","metadata":{"tail":"cut`,
			`{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR_QUOTA_EXHAUSTED`,
			`[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR_QUOTA_EXHAUSTED`,
			`{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR`,
			`[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}],"message":"historical TPU_EXECUTE_ERROR`,
			`[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","metadata":{"note":"historical TPU_EXECUTE_ERROR`,
			`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TPU_EXECUTE_ERROR"},{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}]}}`,
		} {
			if retryable, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusTooManyRequests, nil, []byte(body)); retryable {
				t.Fatalf("non-exact/truncated/mixed non-capacity 429 must NOT resume continuation, body=%s", body)
			}
			if retryable, _ := exec.shouldAntigravityContinuationLegRetryWithErr(context.Background(), auth, http.StatusTooManyRequests, nil, []byte(body), io.ErrUnexpectedEOF); retryable {
				t.Fatalf("non-exact/truncated/mixed non-capacity 429 read-error must NOT resume continuation, body=%s", body)
			}
			if !antigravityContinuationReadErrorRetryBlocked(http.StatusTooManyRequests, nil, []byte(body)) {
				t.Fatalf("non-exact/truncated/mixed non-capacity 429 read-error retry must be blocked, body=%s", body)
			}
		}

		// 429 MODEL_CAPACITY_EXHAUSTED within 60s IS allowed, but does NOT apply the non-429 RetryInfo floor
		// (returns nil floor so capacity backoff stays capped at 5s); >60s is still rejected.
		okCap, delayCap := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusTooManyRequests, nil, []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"15s"}]}}`))
		if !okCap {
			t.Fatal("429 MODEL_CAPACITY_EXHAUSTED with 15s delay should be retryable on continuation leg")
		}
		if delayCap != nil {
			t.Fatalf("429 MODEL_CAPACITY_EXHAUSTED returned non-429 floor %v, want nil", *delayCap)
		}
		okCap61, _ := exec.shouldAntigravityContinuationLegRetry(context.Background(), auth, http.StatusTooManyRequests, nil, []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"61s"}]}}`))
		if okCap61 {
			t.Fatal("429 MODEL_CAPACITY_EXHAUSTED with 61s delay must be rejected by 60s ceiling")
		}
	})
}

func TestAntigravityContinuationBudgetExhaustedSynthesizesMaxTokens(t *testing.T) {
	t.Run("classifier_matches_exact_3_patterns_only", func(t *testing.T) {
		matchCases := []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "invalid_argument_max_output_tokens_exhausted",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"max_output_tokens budget has already been exhausted for this continuation"}}`,
			},
			{
				name:   "out_of_range_input_token_count_exceeds",
				status: http.StatusBadRequest,
				body:   `[{"error":{"code":11,"status":"OUT_OF_RANGE","message":"The input token count exceeds the maximum number of tokens allowed."}}]`,
			},
			{
				name:   "grpc_code_3_more_than_max_tokens_limit",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":3,"message":"Request requires more than the max tokens limit allowed for this model"}}`,
			},
			{
				name:   "quoted_string_grpc_code_3_allowed",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":"3","message":"Request requires more than the max tokens limit allowed for this model"}}`,
			},
			{
				name:   "quoted_string_grpc_code_11_allowed",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":"11","message":"The input token count exceeds the maximum number of tokens allowed."}}`,
			},
			{
				name:   "quoted_string_http_400_allowed",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":"400","status":"INVALID_ARGUMENT","message":"max_output_tokens has already been exhausted"}}`,
			},
		}
		for _, tc := range matchCases {
			if !helps.IsAntigravityContinuationBudgetExhaustedError(tc.status, []byte(tc.body)) {
				t.Fatalf("%s: IsAntigravityContinuationBudgetExhaustedError = false, want true", tc.name)
			}
		}

		rejectCases := []struct {
			name   string
			status int
			body   string
		}{
			{
				name:   "unrelated_400",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"invalid tool schema"}}`,
			},
			{
				name:   "only_half_of_pattern_1",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"max_output_tokens must be positive"}}`,
			},
			{
				name:   "non_400_500_status",
				status: http.StatusInternalServerError,
				body:   `{"error":{"code":500,"status":"INTERNAL","message":"max_output_tokens has already been exhausted"}}`,
			},
			{
				name:   "explicit_grpc_code_9_failed_precondition_without_status_rejected",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":9,"message":"The input token count exceeds the maximum number of tokens allowed"}}`,
			},
			{
				name:   "http_400_with_failed_precondition_status_rejected",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":400,"status":"FAILED_PRECONDITION","message":"max_output_tokens has already been exhausted"}}`,
			},
			{
				name:   "explicit_grpc_code_7_permission_denied_rejected",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":7,"message":"more than the max tokens limit allowed"}}`,
			},
			{
				name:   "quoted_string_grpc_code_9_failed_precondition_rejected",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":"9","message":"The input token count exceeds the maximum number of tokens allowed"}}`,
			},
			{
				name:   "quoted_string_bogus_code_rejected",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":"bogus","message":"max_output_tokens has already been exhausted"}}`,
			},
			{
				name:   "quoted_string_empty_code_rejected",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":"","message":"max_output_tokens has already been exhausted"}}`,
			},
			{
				name:   "null_code_rejected",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":null,"message":"max_output_tokens has already been exhausted"}}`,
			},
			{
				name:   "non_integer_float_code_rejected",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":3.5,"message":"max_output_tokens has already been exhausted"}}`,
			},
			{
				name:   "float64_rounding_fractional_code_rejected",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":3.00000000000000001,"message":"max_output_tokens has already been exhausted"}}`,
			},
			{
				name:   "quoted_float64_rounding_fractional_code_rejected",
				status: http.StatusBadRequest,
				body:   `{"error":{"code":"3.00000000000000001","message":"max_output_tokens has already been exhausted"}}`,
			},
		}
		for _, tc := range rejectCases {
			if helps.IsAntigravityContinuationBudgetExhaustedError(tc.status, []byte(tc.body)) {
				t.Fatalf("%s: IsAntigravityContinuationBudgetExhaustedError = true, want false", tc.name)
			}
		}
	})

	t.Run("synthetic_frame_single_candidate_drops_extra_candidates_and_duplicate_parts", func(t *testing.T) {
		usage := []byte(`{"promptTokenCount":100,"candidatesTokenCount":30,"thoughtsTokenCount":10,"totalTokenCount":140}`)
		lastWrapped := []byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"already emitted 0"}]},"finishReason":"CONTINUATION","continuationToken":"tok-9"},{"content":{"role":"model","parts":[{"text":"already emitted 1"}]},"finishReason":"CONTINUATION"}],"modelVersion":"gemini-4-carbon-high","responseId":"resp-synth-1"}}`)
		synth := helps.SynthesizeAntigravityTerminalMaxTokensFrame(lastWrapped, usage)
		if got := len(ojson.GetBytesNoCopy(synth, "response.candidates").Array()); got != 1 {
			t.Fatalf("wrapped candidates len = %d, want 1 (must drop candidates[1:]); frame=%s", got, synth)
		}
		if got := ojson.GetBytesNoCopy(synth, "response.candidates.0.finishReason").String(); got != "MAX_TOKENS" {
			t.Fatalf("finishReason = %q, want MAX_TOKENS; frame=%s", got, synth)
		}
		if got := ojson.GetBytesNoCopy(synth, "response.candidates.0.content.role").String(); got != "model" {
			t.Fatalf("content.role = %q, want model; frame=%s", got, synth)
		}
		if ojson.GetBytesNoCopy(synth, "response.candidates.0.content.parts").Exists() {
			t.Fatalf("synthetic frame must not duplicate parts; frame=%s", synth)
		}
		if got := ojson.GetBytesNoCopy(synth, "response.modelVersion").String(); got != "gemini-4-carbon-high" {
			t.Fatalf("modelVersion = %q, want gemini-4-carbon-high", got)
		}
		if got := ojson.GetBytesNoCopy(synth, "response.responseId").String(); got != "resp-synth-1" {
			t.Fatalf("responseId = %q, want resp-synth-1", got)
		}
		if got := ojson.GetBytesNoCopy(synth, "response.usageMetadata.totalTokenCount").Int(); got != 140 {
			t.Fatalf("usageMetadata.totalTokenCount = %d, want 140; frame=%s", got, synth)
		}

		lastFlat := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"flat 0"}]},"finishReason":"CONTINUATION"},{"content":{"role":"model","parts":[{"text":"flat 1"}]}}],"modelVersion":"gemini-4-flat","responseId":"resp-flat-1"}`)
		synthFlat := helps.SynthesizeAntigravityTerminalMaxTokensFrame(lastFlat, usage)
		if ojson.GetBytesNoCopy(synthFlat, "response").Exists() {
			t.Fatalf("flat input must keep flat shape: %s", synthFlat)
		}
		if got := len(ojson.GetBytesNoCopy(synthFlat, "candidates").Array()); got != 1 {
			t.Fatalf("flat candidates len = %d, want 1; frame=%s", got, synthFlat)
		}
		if got := ojson.GetBytesNoCopy(synthFlat, "candidates.0.finishReason").String(); got != "MAX_TOKENS" {
			t.Fatalf("flat finishReason = %q, want MAX_TOKENS; frame=%s", got, synthFlat)
		}
		if got := ojson.GetBytesNoCopy(synthFlat, "modelVersion").String(); got != "gemini-4-flat" {
			t.Fatalf("flat modelVersion = %q, want gemini-4-flat", got)
		}
		if got := ojson.GetBytesNoCopy(synthFlat, "usageMetadata.totalTokenCount").Int(); got != 140 {
			t.Fatalf("flat usageMetadata.totalTokenCount = %d, want 140", got)
		}
	})

	for _, inBand := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream_leg2_budget_exhausted_inband=%v", inBand), func(t *testing.T) {
			_ = installFakeTPUSleeper(t, nil)
			var reqCount atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				if reqCount.Add(1) == 1 {
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("X-Leg-Source", "leg1-ok")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Partial output "}]},"finishReason":"CONTINUATION","continuationToken":"tok-budget-2"}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":25,"thoughtsTokenCount":5,"totalTokenCount":150},"modelVersion":"gemini-4-carbon-high","responseId":"resp-budget-stream"}}`+"\n\n")
					return
				}
				errJSON := `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"max_output_tokens has already been exhausted"}}`
				if inBand {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, "data: "+errJSON+"\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, errJSON)
			}))
			defer srv.Close()

			auth := newIssue7882Auth(t.Name(), srv.URL)
			t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
			exec := NewAntigravityExecutor(&config.Config{})
			res, errExec := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "gemini-4-carbon-high",
				Payload: []byte(`{"model":"gemini-4-carbon-high","stream":true,"messages":[{"role":"user","content":"long output"}]}`),
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatOpenAI,
				ResponseFormat: sdktranslator.FormatOpenAI,
				Stream:         true,
			})
			if errExec != nil {
				t.Fatalf("ExecuteStream() error = %v", errExec)
			}
			var gotText strings.Builder
			var gotFinish string
			var gotPrompt, gotComp, gotTotal int64
			for chunk := range res.Chunks {
				if chunk.Err != nil {
					t.Fatalf("expected synthetic MAX_TOKENS completion, got stream error: %v", chunk.Err)
				}
				for _, line := range bytes.Split(chunk.Payload, []byte("\n")) {
					p := helps.JSONPayload(line)
					if len(p) == 0 {
						continue
					}
					if d := ojson.GetBytesNoCopy(p, "choices.0.delta.content"); d.Type == ojson.String {
						gotText.WriteString(d.String())
					}
					if fr := ojson.GetBytesNoCopy(p, "choices.0.finish_reason"); fr.Type == ojson.String && fr.String() != "" {
						gotFinish = fr.String()
					}
					if u := ojson.GetBytesNoCopy(p, "usage"); u.IsObject() {
						gotPrompt = u.Get("prompt_tokens").Int()
						gotComp = u.Get("completion_tokens").Int()
						gotTotal = u.Get("total_tokens").Int()
					}
				}
			}
			if gotText.String() != "Partial output " {
				t.Fatalf("stream text = %q, want %q", gotText.String(), "Partial output ")
			}
			if gotFinish != "length" {
				t.Fatalf("OpenAI finish_reason = %q, want length (from synthetic MAX_TOKENS)", gotFinish)
			}
			if gotPrompt != 120 || gotComp != 30 || gotTotal != 150 {
				t.Fatalf("usage = prompt:%d comp:%d total:%d, want 120/30/150", gotPrompt, gotComp, gotTotal)
			}
			if reqCount.Load() != 2 {
				t.Fatalf("upstream calls = %d, want 2 (no retries on budget exhaustion)", reqCount.Load())
			}
		})

		t.Run(fmt.Sprintf("claude_nonstream_leg2_budget_exhausted_inband=%v", inBand), func(t *testing.T) {
			_ = installFakeTPUSleeper(t, nil)
			var reqCount atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				if reqCount.Add(1) == 1 {
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("X-Leg-Source", "claude-leg1-ok")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Claude leg1 text"}]},"finishReason":"CONTINUATION","continuationToken":"claude-budget-tok-2"}],"usageMetadata":{"promptTokenCount":90,"candidatesTokenCount":14,"totalTokenCount":104},"modelVersion":"claude-sonnet-4-6","responseId":"resp-claude-budget"}}`+"\n\n")
					return
				}
				errJSON := `{"error":{"code":11,"status":"OUT_OF_RANGE","message":"the input token count exceeds the maximum number of tokens allowed"}}`
				if inBand {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, "data: "+errJSON+"\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, errJSON)
			}))
			defer srv.Close()

			auth := newIssue7882Auth(t.Name(), srv.URL)
			t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
			exec := NewAntigravityExecutor(&config.Config{})
			resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "claude-sonnet-4-6",
				Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":[{"role":"user","content":"long"}]}`),
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatClaude,
				ResponseFormat: sdktranslator.FormatClaude,
			})
			if errExec != nil {
				t.Fatalf("Execute() error = %v, want synthetic max_tokens response", errExec)
			}
			if got := ojson.GetBytesNoCopy(resp.Payload, "content.0.text").String(); got != "Claude leg1 text" {
				t.Fatalf("non-stream text = %q, want %q; payload=%s", got, "Claude leg1 text", resp.Payload)
			}
			if got := ojson.GetBytesNoCopy(resp.Payload, "stop_reason").String(); got != "max_tokens" {
				t.Fatalf("stop_reason = %q, want max_tokens; payload=%s", got, resp.Payload)
			}
			if got := resp.Headers.Get("X-Leg-Source"); got != "claude-leg1-ok" {
				t.Fatalf("resp.Headers[X-Leg-Source] = %q, want claude-leg1-ok", got)
			}
			if reqCount.Load() != 2 {
				t.Fatalf("upstream calls = %d, want 2", reqCount.Load())
			}
		})
	}
}

func TestAntigravityAccumulateUsageMetadataReconciliationAndModalities(t *testing.T) {
	leg1 := []byte(`{
		"promptTokenCount": 100,
		"cachedContentTokenCount": 60,
		"toolUsePromptTokenCount": 10,
		"candidatesTokenCount": 20,
		"thoughtsTokenCount": 5,
		"totalTokenCount": 135,
		"promptTokensDetails": [{"modality": "TEXT", "tokenCount": 80}, {"modality": "IMAGE", "tokenCount": 20}],
		"cacheTokensDetails": [{"modality": "TEXT", "tokenCount": 60}],
		"cachedContentTokenDetails": [{"modality": "TEXT", "tokenCount": 60}],
		"candidatesTokensDetails": [{"modality": "TEXT", "tokenCount": 20}],
		"toolUsePromptTokensDetails": [{"modality": "TEXT", "tokenCount": 10}]
	}`)
	leg2 := []byte(`{
		"promptTokenCount": 115,
		"cachedContentTokenCount": 75,
		"toolUsePromptTokenCount": 12,
		"candidatesTokenCount": 30,
		"thoughtsTokenCount": 8,
		"totalTokenCount": 165,
		"promptTokensDetails": [{"modality": "TEXT", "tokenCount": 95}],
		"cacheTokensDetails": [{"modality": "TEXT", "tokenCount": 75}],
		"cachedContentTokenDetails": [{"modality": "TEXT", "tokenCount": 75}],
		"candidatesTokensDetails": [{"modality": "TEXT", "tokenCount": 30}, {"modality": "AUDIO", "tokenCount": 4}],
		"toolUsePromptTokensDetails": [{"modality": "TEXT", "tokenCount": 12}]
	}`)

	merged := helps.AccumulateAntigravityUsageMetadata(leg1, leg2)
	if got := ojson.GetBytesNoCopy(merged, "promptTokenCount").Int(); got != 115 {
		t.Fatalf("promptTokenCount = %d, want 115 (latest, not summed); merged=%s", got, merged)
	}
	if got := ojson.GetBytesNoCopy(merged, "cachedContentTokenCount").Int(); got != 75 {
		t.Fatalf("cachedContentTokenCount = %d, want 75 (latest); merged=%s", got, merged)
	}
	if got := ojson.GetBytesNoCopy(merged, "toolUsePromptTokenCount").Int(); got != 12 {
		t.Fatalf("toolUsePromptTokenCount = %d, want 12 (latest); merged=%s", got, merged)
	}
	if got := ojson.GetBytesNoCopy(merged, "candidatesTokenCount").Int(); got != 50 {
		t.Fatalf("candidatesTokenCount = %d, want 50 (20+30); merged=%s", got, merged)
	}
	if got := ojson.GetBytesNoCopy(merged, "thoughtsTokenCount").Int(); got != 13 {
		t.Fatalf("thoughtsTokenCount = %d, want 13 (5+8); merged=%s", got, merged)
	}
	// totalTokenCount = latest prompt(115) + summed candidates(50) + summed thoughts(13) + latest toolUsePrompt(12) = 190
	if got := ojson.GetBytesNoCopy(merged, "totalTokenCount").Int(); got != 190 {
		t.Fatalf("totalTokenCount = %d, want 190; merged=%s", got, merged)
	}

	// Verify modality detail arrays: latest for prompt/cache/toolUse, summed for candidates.
	toMap := func(field string) map[string]int64 {
		res := make(map[string]int64)
		for _, item := range ojson.GetBytesNoCopy(merged, field).Array() {
			res[item.Get("modality").String()] = item.Get("tokenCount").Int()
		}
		return res
	}
	if got := toMap("promptTokensDetails"); got["TEXT"] != 95 || got["IMAGE"] != 20 {
		t.Fatalf("promptTokensDetails = %v, want TEXT:95 IMAGE:20", got)
	}
	if got := toMap("cacheTokensDetails"); got["TEXT"] != 75 {
		t.Fatalf("cacheTokensDetails = %v, want TEXT:75", got)
	}
	if got := toMap("cachedContentTokenDetails"); got["TEXT"] != 75 {
		t.Fatalf("cachedContentTokenDetails = %v, want TEXT:75", got)
	}
	if got := toMap("candidatesTokensDetails"); got["TEXT"] != 50 || got["AUDIO"] != 4 {
		t.Fatalf("candidatesTokensDetails = %v, want TEXT:50 AUDIO:4", got)
	}
	if got := toMap("toolUsePromptTokensDetails"); got["TEXT"] != 12 {
		t.Fatalf("toolUsePromptTokensDetails = %v, want TEXT:12", got)
	}

	// Leg 3 omitting promptTokenCount, cachedContentTokenCount, toolUsePromptTokenCount,
	// and modality arrays must preserve prior values.
	leg3Omitted := []byte(`{"candidatesTokenCount":10,"thoughtsTokenCount":2,"totalTokenCount":12}`)
	merged3 := helps.AccumulateAntigravityUsageMetadata(merged, leg3Omitted)
	if got := ojson.GetBytesNoCopy(merged3, "promptTokenCount").Int(); got != 115 {
		t.Fatalf("leg3 omitted promptTokenCount = %d, want preserved 115; merged=%s", got, merged3)
	}
	if got := ojson.GetBytesNoCopy(merged3, "cachedContentTokenCount").Int(); got != 75 {
		t.Fatalf("leg3 omitted cachedContentTokenCount = %d, want preserved 75; merged=%s", got, merged3)
	}
	if got := ojson.GetBytesNoCopy(merged3, "toolUsePromptTokenCount").Int(); got != 12 {
		t.Fatalf("leg3 omitted toolUsePromptTokenCount = %d, want preserved 12; merged=%s", got, merged3)
	}
	if got := ojson.GetBytesNoCopy(merged3, "candidatesTokenCount").Int(); got != 60 {
		t.Fatalf("leg3 candidatesTokenCount = %d, want 60; merged=%s", got, merged3)
	}
	if got := ojson.GetBytesNoCopy(merged3, "thoughtsTokenCount").Int(); got != 15 {
		t.Fatalf("leg3 thoughtsTokenCount = %d, want 15; merged=%s", got, merged3)
	}
	if got := ojson.GetBytesNoCopy(merged3, "totalTokenCount").Int(); got != 202 {
		t.Fatalf("leg3 totalTokenCount = %d, want 202 (115+60+15+12); merged=%s", got, merged3)
	}

	// Leg 4 explicitly reporting 0 for promptTokenCount, cachedContentTokenCount,
	// toolUsePromptTokenCount, and latest modality counts MUST update those fields
	// to 0 (not keep stale values) and recompute totalTokenCount.
	leg4ExplicitZero := []byte(`{"promptTokenCount":0,"cachedContentTokenCount":0,"toolUsePromptTokenCount":0,"candidatesTokenCount":5,"cacheTokensDetails":[{"modality":"TEXT","tokenCount":0}],"toolUsePromptTokensDetails":[{"modality":"TEXT","tokenCount":0}]}`)
	merged4 := helps.AccumulateAntigravityUsageMetadata(merged3, leg4ExplicitZero)
	if got := ojson.GetBytesNoCopy(merged4, "promptTokenCount").Int(); got != 0 {
		t.Fatalf("leg4 explicit promptTokenCount=0 got %d, want 0; merged=%s", got, merged4)
	}
	if got := ojson.GetBytesNoCopy(merged4, "cachedContentTokenCount").Int(); got != 0 {
		t.Fatalf("leg4 explicit cachedContentTokenCount=0 got %d, want 0; merged=%s", got, merged4)
	}
	if got := ojson.GetBytesNoCopy(merged4, "toolUsePromptTokenCount").Int(); got != 0 {
		t.Fatalf("leg4 explicit toolUsePromptTokenCount=0 got %d, want 0; merged=%s", got, merged4)
	}
	if got := ojson.GetBytesNoCopy(merged4, "cacheTokensDetails.0.tokenCount").Int(); got != 0 {
		t.Fatalf("leg4 explicit cacheTokensDetails[0].tokenCount=0 got %d, want 0; merged=%s", got, merged4)
	}
	if got := ojson.GetBytesNoCopy(merged4, "toolUsePromptTokensDetails.0.tokenCount").Int(); got != 0 {
		t.Fatalf("leg4 explicit toolUsePromptTokensDetails[0].tokenCount=0 got %d, want 0; merged=%s", got, merged4)
	}
	if got := ojson.GetBytesNoCopy(merged4, "totalTokenCount").Int(); got != 80 {
		t.Fatalf("leg4 totalTokenCount = %d, want 80 (0+65+15+0); merged=%s", got, merged4)
	}

	// Direct 2-leg contrast: omitted promptTokenCount preserves 50 (total=55),
	// while explicit promptTokenCount=0 updates to 0 (total=5).
	basePrompt50 := []byte(`{"promptTokenCount":50}`)
	withOmittedPrompt := helps.AccumulateAntigravityUsageMetadata(basePrompt50, []byte(`{"candidatesTokenCount":5}`))
	if gotP, gotT := ojson.GetBytesNoCopy(withOmittedPrompt, "promptTokenCount").Int(), ojson.GetBytesNoCopy(withOmittedPrompt, "totalTokenCount").Int(); gotP != 50 || gotT != 55 {
		t.Fatalf("omitted promptTokenCount got (prompt=%d, total=%d), want (50, 55); merged=%s", gotP, gotT, withOmittedPrompt)
	}
	withZeroPrompt := helps.AccumulateAntigravityUsageMetadata(basePrompt50, []byte(`{"promptTokenCount":0,"candidatesTokenCount":5}`))
	if gotP, gotT := ojson.GetBytesNoCopy(withZeroPrompt, "promptTokenCount").Int(), ojson.GetBytesNoCopy(withZeroPrompt, "totalTokenCount").Int(); gotP != 0 || gotT != 5 {
		t.Fatalf("explicit promptTokenCount=0 got (prompt=%d, total=%d), want (0, 5); merged=%s", gotP, gotT, withZeroPrompt)
	}
}

func TestAntigravityFullNativeContinuationFilterAbortsAcrossAll4Paths(t *testing.T) {
	cfg := &config.Config{
		Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-3-flash", Protocol: "antigravity"}},
				Params: []string{"continuationToken"},
			}},
		},
	}

	var upstreamCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"should not run"}]},"finishReason":"STOP"}]}}`)
	}))
	defer srv.Close()

	exec := NewAntigravityExecutor(cfg)
	auth := newIssue7882Auth(t.Name(), srv.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

	cases := []struct {
		name    string
		format  sdktranslator.Format
		stream  bool
		payload []byte
	}{
		{
			name:    "gemini_stream_full_native",
			format:  sdktranslator.FormatGemini,
			stream:  true,
			payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"continuationToken":"full-filter-gem-stream","sessionId":"sess-full-1"}`),
		},
		{
			name:    "antigravity_stream_full_native",
			format:  sdktranslator.FormatAntigravity,
			stream:  true,
			payload: []byte(`{"model":"gemini-3-flash","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"continuationToken":"full-filter-ag-stream","sessionId":"sess-full-2"}}`),
		},
		{
			name:    "gemini_unary_full_native",
			format:  sdktranslator.FormatGemini,
			stream:  false,
			payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"continuationToken":"full-filter-gem-unary","sessionId":"sess-full-3"}`),
		},
		{
			name:    "antigravity_unary_full_native",
			format:  sdktranslator.FormatAntigravity,
			stream:  false,
			payload: []byte(`{"model":"gemini-3-flash","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"continuationToken":"full-filter-ag-unary","sessionId":"sess-full-4"}}`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := cliproxyexecutor.Request{Model: "gemini-3-flash", Payload: tc.payload}
			opts := cliproxyexecutor.Options{
				SourceFormat:   tc.format,
				ResponseFormat: tc.format,
				Stream:         tc.stream,
			}
			var gotErr error
			if tc.stream {
				res, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
				gotErr = errStream
				if gotErr == nil && res != nil {
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							gotErr = chunk.Err
						}
					}
				}
			} else {
				_, gotErr = exec.Execute(context.Background(), auth, req, opts)
			}
			if gotErr == nil || !strings.Contains(gotErr.Error(), "continuationToken") {
				t.Fatalf("expected explicit error mentioning filtered continuationToken, got %v", gotErr)
			}
		})
	}
	if got := upstreamCalls.Load(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0 when full native continuationToken is filtered", got)
	}
}

func TestAntigravityContinuationReadErrorUses60sClassifierAndExcludesOrdinary429(t *testing.T) {
	for _, mode := range []string{"stream", "claude_nonstream"} {
		for _, tc := range []struct {
			name           string
			statusCode     int
			headers        http.Header
			partialBody    string
			readErr        error
			wantLeg2Calls  int32
			wantRetryFloor time.Duration
			wantSuccess    bool
		}{
			{
				name:          "503_retry_after_90s_tpu_read_error_does_not_retry",
				statusCode:    http.StatusServiceUnavailable,
				headers:       http.Header{"Retry-After": []string{"90"}, "Content-Type": []string{"application/json"}},
				partialBody:   `{"error":{"code":503,"status":"UNAVAILABLE","message":"overloaded"`,
				readErr:       errors.New("incomplete envelope: unexpected eof"),
				wantLeg2Calls: 1,
				wantSuccess:   false,
			},
			{
				name:          "ordinary_429_tpu_read_error_does_not_retry",
				statusCode:    http.StatusTooManyRequests,
				headers:       http.Header{"Retry-After": []string{"2"}, "Content-Type": []string{"application/json"}},
				partialBody:   `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","message":"quota"`,
				readErr:       errors.New("incomplete envelope: unexpected eof"),
				wantLeg2Calls: 1,
				wantSuccess:   false,
			},
			{
				name:          "truncated_array_429_quota_exhausted_with_tpu_message_does_not_retry",
				statusCode:    http.StatusTooManyRequests,
				headers:       http.Header{"Retry-After": []string{"2"}, "Content-Type": []string{"application/json"}},
				partialBody:   `[{"error":{"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED"}],"message":"historical TPU_EXECUTE_ERROR`,
				readErr:       io.ErrUnexpectedEOF,
				wantLeg2Calls: 1,
				wantSuccess:   false,
			},
			{
				name:           "503_retry_after_10s_tpu_read_error_retries_with_floor",
				statusCode:     http.StatusServiceUnavailable,
				headers:        http.Header{"Retry-After": []string{"10"}, "Content-Type": []string{"application/json"}},
				partialBody:    `{"error":{"code":503,"status":"UNAVAILABLE","message":"temporary"`,
				readErr:        errors.New("incomplete envelope: unexpected eof"),
				wantLeg2Calls:  2,
				wantRetryFloor: 10 * time.Second,
				wantSuccess:    true,
			},
			{
				name:           "503_retry_after_10s_eof_read_error_retries_with_floor",
				statusCode:     http.StatusServiceUnavailable,
				headers:        http.Header{"Retry-After": []string{"10"}, "Content-Type": []string{"application/json"}},
				partialBody:    `{"error":{"code":503,"status":"UNAVAILABLE","message":"temporary"`,
				readErr:        io.ErrUnexpectedEOF,
				wantLeg2Calls:  2,
				wantRetryFloor: 10 * time.Second,
				wantSuccess:    true,
			},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				sleeps := installFakeTPUSleeper(t, nil)
				var calls atomic.Int32
				var leg2Calls atomic.Int32
				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					_, _ = io.ReadAll(req.Body)
					if calls.Add(1) == 1 {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader("data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"leg1 "}]},"finishReason":"CONTINUATION","continuationToken":"read-err-tok-2"}],"usageMetadata":{"promptTokenCount":40,"candidatesTokenCount":5,"totalTokenCount":45}}}` + "\n\n")),
						}, nil
					}
					if leg2Calls.Add(1) == 1 {
						return &http.Response{
							StatusCode: tc.statusCode,
							Header:     tc.headers.Clone(),
							Body: &failingBodyReadCloser{
								prefix: []byte(tc.partialBody),
								err:    tc.readErr,
							},
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body:       io.NopCloser(strings.NewReader("data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"leg2-ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":0,"candidatesTokenCount":6,"totalTokenCount":6}}}` + "\n\n")),
					}, nil
				})

				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth(t.Name(), "https://daily-cloudcode-pa.googleapis.com")
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				var gotErr error
				if mode == "stream" {
					res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
						Model:   "gemini-4-carbon-high",
						Payload: []byte(`{"model":"gemini-4-carbon-high","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatOpenAI,
						ResponseFormat: sdktranslator.FormatOpenAI,
						Stream:         true,
					})
					gotErr = errStream
					if gotErr == nil && res != nil {
						for chunk := range res.Chunks {
							if chunk.Err != nil {
								gotErr = chunk.Err
							}
						}
					}
				} else {
					_, gotErr = exec.Execute(ctx, auth, cliproxyexecutor.Request{
						Model:   "claude-sonnet-4-6",
						Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatClaude,
						ResponseFormat: sdktranslator.FormatClaude,
					})
				}

				if tc.wantSuccess && gotErr != nil {
					t.Fatalf("expected retry success, got error: %v", gotErr)
				}
				if !tc.wantSuccess && gotErr == nil {
					t.Fatal("expected error without continuation retry, got nil")
				}
				if got := leg2Calls.Load(); got != tc.wantLeg2Calls {
					t.Fatalf("leg2Calls = %d, want %d", got, tc.wantLeg2Calls)
				}
				if tc.wantRetryFloor > 0 {
					if len(*sleeps) != 1 || (*sleeps)[0] != tc.wantRetryFloor {
						t.Fatalf("sleeps = %v, want [%s]", *sleeps, tc.wantRetryFloor)
					}
				} else if len(*sleeps) != 0 {
					t.Fatalf("sleeps = %v, want none", *sleeps)
				}
			})
		}
	}
}

func TestAntigravityContinuationBudgetExhaustedRespectsStopRulesAndRejectsCode9(t *testing.T) {
	t.Run("stream_and_claude_nonstream_reject_inband_grpc_code_9_as_error", func(t *testing.T) {
		for _, mode := range []string{"stream", "claude_nonstream"} {
			t.Run(mode, func(t *testing.T) {
				_ = installFakeTPUSleeper(t, nil)
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					if calls.Add(1) == 1 {
						_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part1"}]},"finishReason":"CONTINUATION","continuationToken":"tok-code9-2"}]}}`+"\n\n")
						return
					}
					_, _ = io.WriteString(w, "data: "+`{"error":{"code":9,"message":"The input token count exceeds the maximum number of tokens allowed"}}`+"\n\n")
				}))
				defer srv.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth(t.Name(), srv.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				var gotErr error
				if mode == "stream" {
					res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
						Model:   "gemini-4-carbon-high",
						Payload: []byte(`{"model":"gemini-4-carbon-high","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatOpenAI,
						ResponseFormat: sdktranslator.FormatOpenAI,
						Stream:         true,
					})
					gotErr = errStream
					if gotErr == nil && res != nil {
						for chunk := range res.Chunks {
							if chunk.Err != nil {
								gotErr = chunk.Err
							}
						}
					}
				} else {
					_, gotErr = exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
						Model:   "claude-sonnet-4-6",
						Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatClaude,
						ResponseFormat: sdktranslator.FormatClaude,
					})
				}
				if gotErr == nil {
					t.Fatal("expected error for gRPC code 9 FAILED_PRECONDITION, got synthetic MAX_TOKENS success")
				}
			})
		}
	})

	t.Run("configured_request_scoped_stop_rule_takes_precedence_over_synthetic_max_tokens", func(t *testing.T) {
		for _, mode := range []string{"stream", "claude_nonstream"} {
			for _, inBand := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s_inband=%v", mode, inBand), func(t *testing.T) {
					_ = installFakeTPUSleeper(t, nil)
					var calls atomic.Int32
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						_, _ = io.ReadAll(r.Body)
						if calls.Add(1) == 1 {
							w.Header().Set("Content-Type", "text/event-stream")
							w.WriteHeader(http.StatusOK)
							_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"leg1"}]},"finishReason":"CONTINUATION","continuationToken":"tok-stop-2"}]}}`+"\n\n")
							return
						}
						errJSON := `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"max_output_tokens has already been exhausted"}}`
						if inBand {
							w.Header().Set("Content-Type", "text/event-stream")
							w.WriteHeader(http.StatusOK)
							_, _ = io.WriteString(w, "data: "+errJSON+"\n\n")
							return
						}
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, errJSON)
					}))
					defer srv.Close()

					cfg := &config.Config{
						OAuthRequestScopedErrors: map[string][]config.RequestScopedErrorRule{
							"antigravity": {{
								Status: http.StatusBadRequest,
								Match:  []string{"has already been exhausted"},
								Action: cliproxyauth.RequestScopedActionStop,
							}},
						},
					}
					exec := NewAntigravityExecutor(cfg)
					auth := newIssue7882Auth(t.Name(), srv.URL)
					t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

					var gotErr error
					if mode == "stream" {
						res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
							Model:   "gemini-4-carbon-high",
							Payload: []byte(`{"model":"gemini-4-carbon-high","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
						}, cliproxyexecutor.Options{
							SourceFormat:   sdktranslator.FormatOpenAI,
							ResponseFormat: sdktranslator.FormatOpenAI,
							Stream:         true,
						})
						gotErr = errStream
						if gotErr == nil && res != nil {
							for chunk := range res.Chunks {
								if chunk.Err != nil {
									gotErr = chunk.Err
								}
							}
						}
					} else {
						_, gotErr = exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
							Model:   "claude-sonnet-4-6",
							Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
						}, cliproxyexecutor.Options{
							SourceFormat:   sdktranslator.FormatClaude,
							ResponseFormat: sdktranslator.FormatClaude,
						})
					}
					if gotErr == nil {
						t.Fatal("expected request-scoped stop rule error, got synthetic MAX_TOKENS success")
					}
				})
			}
		}
	})
}

func TestAntigravityDirectV1InternalAutoContinuationAbortsWithStrayOuterTokenWhenFiltered(t *testing.T) {
	for _, mode := range []string{"stream", "claude_nonstream"} {
		t.Run(mode, func(t *testing.T) {
			var upstreamCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				callNum := upstreamCalls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				if callNum == 1 {
					_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part1"}]},"finishReason":"CONTINUATION","continuationToken":"leg2-filtered-tok"}]}}`+"\n\n")
					return
				}
				_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"should-never-send"}]},"finishReason":"STOP"}]}}`+"\n\n")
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
			t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

			var gotErr error
			if mode == "stream" {
				// Leg 1 carries request.continuation_token (not matched by camelCase filter)
				// plus a stray outer continuation_token. Leg 2 replaces request.continuation_token
				// with request.continuationToken, which the user filter strips; the wire guard
				// must abort despite the stray outer continuation_token.
				res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "gemini-3-flash",
					Payload: []byte(`{"model":"gemini-3-flash","continuation_token":"stale-outer-tok","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"continuation_token":"leg1-snake-tok"}}`),
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatOpenAI,
					Stream:         true,
				})
				gotErr = errStream
				if gotErr == nil && res != nil {
					for chunk := range res.Chunks {
						if chunk.Err != nil {
							gotErr = chunk.Err
						}
					}
				}
			} else {
				_, gotErr = exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "claude-sonnet-4-6",
					Payload: []byte(`{"model":"claude-sonnet-4-6","continuation_token":"stale-outer-tok","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"continuation_token":"leg1-snake-tok"}}`),
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatClaude,
				})
			}

			if gotErr == nil || !strings.Contains(gotErr.Error(), "continuationToken") {
				t.Fatalf("expected explicit error mentioning filtered continuationToken, got %v", gotErr)
			}
			if got := upstreamCalls.Load(); got != 1 {
				t.Fatalf("upstream calls = %d, want 1 (leg 2 must never be sent when wire continuationToken is filtered)", got)
			}
		})
	}
}

func TestAntigravityContinuationBudgetExhaustedStringCodesInExecutor(t *testing.T) {
	cases := []struct {
		name      string
		codeJSON  string
		message   string
		wantSynth bool
	}{
		{
			name:      "string_code_9_rejected",
			codeJSON:  `"9"`,
			message:   "The input token count exceeds the maximum number of tokens allowed",
			wantSynth: false,
		},
		{
			name:      "string_code_bogus_rejected",
			codeJSON:  `"bogus"`,
			message:   "max_output_tokens has already been exhausted",
			wantSynth: false,
		},
		{
			name:      "string_code_3_synthesizes_max_tokens",
			codeJSON:  `"3"`,
			message:   "Request requires more than the max tokens limit allowed",
			wantSynth: true,
		},
		{
			name:      "string_code_11_synthesizes_max_tokens",
			codeJSON:  `"11"`,
			message:   "The input token count exceeds the maximum number of tokens allowed",
			wantSynth: true,
		},
	}

	for _, mode := range []string{"stream", "claude_nonstream"} {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				_ = installFakeTPUSleeper(t, nil)
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					if calls.Add(1) == 1 {
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, "data: "+`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"leg1"}]},"finishReason":"CONTINUATION","continuationToken":"tok-str-code-2"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":4,"totalTokenCount":54}}}`+"\n\n")
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, fmt.Sprintf(`{"error":{"code":%s,"message":%q}}`, tc.codeJSON, tc.message))
				}))
				defer srv.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth(t.Name(), srv.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				var gotErr error
				var output string
				if mode == "stream" {
					res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
						Model:   "gemini-4-carbon-high",
						Payload: []byte(`{"model":"gemini-4-carbon-high","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatOpenAI,
						ResponseFormat: sdktranslator.FormatOpenAI,
						Stream:         true,
					})
					gotErr = errStream
					if gotErr == nil && res != nil {
						var sb strings.Builder
						for chunk := range res.Chunks {
							if chunk.Err != nil {
								gotErr = chunk.Err
							}
							sb.Write(chunk.Payload)
						}
						output = sb.String()
					}
				} else {
					resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
						Model:   "claude-sonnet-4-6",
						Payload: []byte(`{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`),
					}, cliproxyexecutor.Options{
						SourceFormat:   sdktranslator.FormatClaude,
						ResponseFormat: sdktranslator.FormatClaude,
					})
					gotErr = errExec
					output = string(resp.Payload)
				}

				if tc.wantSynth {
					if gotErr != nil {
						t.Fatalf("expected synthetic MAX_TOKENS completion, got error: %v", gotErr)
					}
					if mode == "stream" && !strings.Contains(output, `"finish_reason":"length"`) {
						t.Fatalf("stream output missing length finish_reason: %s", output)
					}
					if mode == "claude_nonstream" && !strings.Contains(output, `"stop_reason":"max_tokens"`) {
						t.Fatalf("claude output missing max_tokens stop_reason: %s", output)
					}
				} else if gotErr == nil {
					t.Fatalf("expected explicit error for %s, got synthetic MAX_TOKENS output=%s", tc.name, output)
				}
			})
		}
	}
}

func TestAntigravityLazyProjectDiscoveryCachesPaidTierPerCredential(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)

	var passACount atomic.Int32
	var passBCount atomic.Int32
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		switch req.Header.Get("Authorization") {
		case "Bearer tok-lazy-a":
			switch passACount.Add(1) {
			case 1:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"proj-lazy-a","currentTier":{"id":"free-tier"}}`)),
				}, nil
			case 2:
				if !strings.Contains(string(body), `"cloudaicompanionProject":"proj-lazy-a"`) {
					t.Errorf("pass 2 missing cloudaicompanionProject: %s", body)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"proj-lazy-a","paidTier":{"id":"g1-pro-tier"}}`)),
				}, nil
			default:
				t.Errorf("unexpected extra loadCodeAssist call for authA")
				return nil, errors.New("unexpected extra call")
			}
		case "Bearer tok-lazy-b":
			passBCount.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"cloudaicompanionProject":"proj-lazy-b","currentTier":{"id":"free-tier"}}`)),
			}, nil
		default:
			t.Errorf("unexpected Authorization header: %s", req.Header.Get("Authorization"))
			return nil, errors.New("unexpected auth")
		}
	})

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
	exec := NewAntigravityExecutor(&config.Config{})

	authA := &cliproxyauth.Auth{
		ID:                "auth-lazy-tier-a",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "tok-lazy-a",
			"refresh_token": "rt-lazy-a",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	authB := &cliproxyauth.Auth{
		ID:                "auth-lazy-tier-b",
		Provider:          "antigravity",
		RegistrationEpoch: 1,
		Metadata: map[string]any{
			"access_token":  "tok-lazy-b",
			"refresh_token": "rt-lazy-b",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}

	projectIDA, errProjA := exec.projectIDForRequest(ctx, authA, "tok-lazy-a", true)
	if errProjA != nil {
		t.Fatalf("projectIDForRequest(authA) error = %v", errProjA)
	}
	if projectIDA != "proj-lazy-a" {
		t.Fatalf("projectIDA = %q, want proj-lazy-a", projectIDA)
	}
	if passACount.Load() != 2 {
		t.Fatalf("authA loadCodeAssist passes = %d, want 2", passACount.Load())
	}
	// Shared auth metadata must NOT be mutated by lazy discovery.
	if _, exists := authA.Metadata["paid_tier"]; exists {
		t.Fatalf("authA.Metadata[paid_tier] was mutated unexpectedly: %v", authA.Metadata["paid_tier"])
	}
	if _, exists := authA.Metadata["project_id"]; exists {
		t.Fatalf("authA.Metadata[project_id] was mutated unexpectedly: %v", authA.Metadata["project_id"])
	}

	// Subsequent tier resolution for authA uses cached pass-2 paidTier.
	if got := resolveAntigravityUserTierWithSelection(authA, cliproxyauth.AntigravityModelSelection{}); got != "g1-pro-tier" {
		t.Fatalf("resolveAntigravityUserTierWithSelection(authA) = %q, want g1-pro-tier", got)
	}
	// Second lazy project lookup hits cache without extra loadCodeAssist calls.
	if projectIDA2, errProjA2 := exec.projectIDForRequest(ctx, authA, "tok-lazy-a", true); errProjA2 != nil || projectIDA2 != "proj-lazy-a" {
		t.Fatalf("cached projectIDForRequest(authA) = (%q, %v), want (proj-lazy-a, nil)", projectIDA2, errProjA2)
	}
	if passACount.Load() != 2 {
		t.Fatalf("expected cache hit on second lookup, got %d loadCodeAssist calls", passACount.Load())
	}

	// Explicit metadata or live selection tier still takes precedence over cached lazy paidTier.
	if got := resolveAntigravityUserTierWithSelection(authA, cliproxyauth.AntigravityModelSelection{AICodeUserTier: "g1-ultra-tier"}); got != "g1-ultra-tier" {
		t.Fatalf("selection tier priority = %q, want g1-ultra-tier", got)
	}
	authAExplicit := authA.Clone()
	authAExplicit.Metadata["paid_tier"] = "explicit-paid-tier"
	if got := resolveAntigravityUserTierWithSelection(authAExplicit, cliproxyauth.AntigravityModelSelection{}); got != "explicit-paid-tier" {
		t.Fatalf("explicit metadata paid_tier priority = %q, want explicit-paid-tier", got)
	}

	// Matching explicit project_id reuses the cached paidTier; switching project_id
	// to a different project under the same auth/grant/generation must NOT reuse it.
	authASameProject := authA.Clone()
	authASameProject.Metadata["project_id"] = "proj-lazy-a"
	if got := antigravityCachedLazyPaidTier(authASameProject); got != "g1-pro-tier" {
		t.Fatalf("antigravityCachedLazyPaidTier(same project) = %q, want g1-pro-tier", got)
	}
	if got := resolveAntigravityUserTierWithSelection(authASameProject, cliproxyauth.AntigravityModelSelection{}); got != "g1-pro-tier" {
		t.Fatalf("resolveAntigravityUserTierWithSelection(same project) = %q, want g1-pro-tier", got)
	}
	authASwitchedProject := authA.Clone()
	authASwitchedProject.Metadata["project_id"] = "proj-switched-b"
	if got := antigravityCachedLazyPaidTier(authASwitchedProject); got != "" {
		t.Fatalf("antigravityCachedLazyPaidTier(switched project) = %q, want empty", got)
	}
	if got := resolveAntigravityUserTierWithSelection(authASwitchedProject, cliproxyauth.AntigravityModelSelection{}); got != "" {
		t.Fatalf("resolveAntigravityUserTierWithSelection(switched project) = %q, want empty", got)
	}

	// Per-credential isolation: authB must NOT see authA's cached paidTier.
	if got := resolveAntigravityUserTierWithSelection(authB, cliproxyauth.AntigravityModelSelection{}); got != "" {
		t.Fatalf("authB before discovery resolved tier = %q, want empty", got)
	}
	projectIDB, errProjB := exec.projectIDForRequest(ctx, authB, "tok-lazy-b", true)
	if errProjB != nil || projectIDB != "proj-lazy-b" {
		t.Fatalf("projectIDForRequest(authB) = (%q, %v), want (proj-lazy-b, nil)", projectIDB, errProjB)
	}
	if got := resolveAntigravityUserTierWithSelection(authB, cliproxyauth.AntigravityModelSelection{}); got != "" {
		t.Fatalf("authB without paidTier resolved tier = %q, want empty", got)
	}
	if passBCount.Load() != 2 {
		t.Fatalf("authB loadCodeAssist passes = %d, want 2", passBCount.Load())
	}
}

type failingAfterPrefixReadCloser struct {
	prefix *strings.Reader
	err    error
}

func (r *failingAfterPrefixReadCloser) Read(p []byte) (int, error) {
	if r.prefix != nil && r.prefix.Len() > 0 {
		return r.prefix.Read(p)
	}
	return 0, r.err
}

func (r *failingAfterPrefixReadCloser) Close() error {
	return nil
}

func TestAntigravityStreamContinuationLeg2RefusesRetryAfterObservedPayload_NEW02(t *testing.T) {
	const model = "gemini-3.7-flash"
	leg1SSE := "data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"leg1 "}]},"finishReason":"CONTINUATION","continuationToken":"tok-new02"}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":5,"totalTokenCount":55}}}` + "\n\n"
	// Non-error JSON frame with empty parts (mutates streamUsage/replayAccumulator
	// without emitting a downstream client chunk, keeping legEmittedToClient=false).
	leg2MetaSSE := "data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[]}}],"usageMetadata":{"candidatesTokenCount":7,"totalTokenCount":7}}}` + "\n\n"
	retryableInBandErr := "data: " + `{"error":{"code":503,"status":"UNAVAILABLE","message":"PREFILL_QUEUE_OVERLOADED"}}` + "\n\n"
	leg2SuccessSSE := "data: " + `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"leg2 ok"}]},"finishReason":"STOP"}],"usageMetadata":{"candidatesTokenCount":9,"totalTokenCount":9}}}` + "\n\n"

	t.Run("in_band_error_after_non_error_payload_on_leg2_does_not_retry", func(t *testing.T) {
		installFakeTPUSleeper(t, nil)
		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			n := reqCount.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if n == 1 {
				_, _ = io.WriteString(w, leg1SSE)
				return
			}
			_, _ = io.WriteString(w, leg2MetaSSE+retryableInBandErr)
		}))
		defer srv.Close()

		auth := newIssue7882Auth("new02-inband-after-payload", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		exec := NewAntigravityExecutor(&config.Config{})
		streamRes, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"gemini-3.7-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var gotErr error
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				gotErr = chunk.Err
			}
		}
		if gotErr == nil {
			t.Fatal("expected stream error on leg 2 in-band error after observed payload, got nil")
		}
		if got := reqCount.Load(); got != 2 {
			t.Fatalf("upstream requests = %d, want 2 (no leg-2 retry after observed payload)", got)
		}
	})

	t.Run("scanner_err_after_non_error_payload_on_leg2_does_not_retry", func(t *testing.T) {
		installFakeTPUSleeper(t, nil)
		var reqCount atomic.Int32
		rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			_, _ = io.ReadAll(r.Body)
			n := reqCount.Add(1)
			if n == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(leg1SSE)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body: &failingAfterPrefixReadCloser{
					prefix: strings.NewReader(leg2MetaSSE),
					err:    errors.New("PREFILL_QUEUE_OVERLOADED"),
				},
			}, nil
		})
		auth := newIssue7882Auth("new02-scanner-after-payload", "https://example.com")
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
		exec := NewAntigravityExecutor(&config.Config{})
		streamRes, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"gemini-3.7-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for range streamRes.Chunks {
		}
		if got := reqCount.Load(); got != 2 {
			t.Fatalf("upstream requests = %d, want 2 (no leg-2 retry after observed payload on scanner.Err)", got)
		}
	})

	t.Run("first_frame_in_band_error_on_leg2_before_any_payload_still_retries", func(t *testing.T) {
		installFakeTPUSleeper(t, nil)
		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			n := reqCount.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			switch n {
			case 1:
				_, _ = io.WriteString(w, leg1SSE)
			case 2:
				_, _ = io.WriteString(w, retryableInBandErr)
			default:
				_, _ = io.WriteString(w, leg2SuccessSSE)
			}
		}))
		defer srv.Close()

		auth := newIssue7882Auth("new02-inband-first-frame", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		exec := NewAntigravityExecutor(&config.Config{})
		streamRes, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"gemini-3.7-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		var out strings.Builder
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("unexpected chunk error after leg-2 first-frame retry: %v", chunk.Err)
			}
			out.Write(chunk.Payload)
		}
		if got := reqCount.Load(); got != 3 {
			t.Fatalf("upstream requests = %d, want 3 (leg 1 + leg 2 retry + leg 2 success)", got)
		}
		if !strings.Contains(out.String(), "leg2 ok") {
			t.Fatalf("expected leg2 ok in output, got: %s", out.String())
		}
	})
}

func TestAntigravityUnaryExecuteContinuation(t *testing.T) {
	const model = "gemini-3-flash"

	t.Run("non_native_openai_follows_multi_leg_continuation_and_aggregates_usage", func(t *testing.T) {
		var reqCount atomic.Int32
		var leg1ReqID string
		var leg2ReqID string
		var leg2Path string
		var leg2ContToken string
		var leg2HasContents bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			n := reqCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				leg1ReqID = ojson.GetBytesNoCopy(body, "requestId").String()
				_, _ = io.WriteString(w, `{"response":{"responseId":"resp-unary-1","modelVersion":"gemini-3-flash","candidates":[{"content":{"role":"model","parts":[{"text":"Hello "}]},"finishReason":"CONTINUATION","continuationToken":"tok-unary-leg-2","safetyRatings":[{"category":"HARM_CATEGORY_HATE_SPEECH","probability":"NEGLIGIBLE"}]}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14}}}`)
				return
			}
			leg2Path = r.URL.Path
			leg2ReqID = ojson.GetBytesNoCopy(body, "requestId").String()
			leg2ContToken = ojson.GetBytesNoCopy(body, "request.continuationToken").String()
			leg2HasContents = ojson.GetBytesNoCopy(body, "request.contents").Exists()
			_, _ = io.WriteString(w, `{"response":{"responseId":"resp-unary-1","modelVersion":"gemini-3-flash","candidates":[{"content":{"role":"model","parts":[{"text":"world!"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":6,"totalTokenCount":16}}}`)
		}))
		defer srv.Close()

		auth := newIssue7882Auth("new01-unary-openai-cont", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		exec := NewAntigravityExecutor(&config.Config{})

		resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"say hello world"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         false,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if got := reqCount.Load(); got != 2 {
			t.Fatalf("upstream requests = %d, want 2", got)
		}
		if leg2Path != antigravityGeneratePath {
			t.Fatalf("leg 2 path = %q, want %q", leg2Path, antigravityGeneratePath)
		}
		if leg2ContToken != "tok-unary-leg-2" {
			t.Fatalf("leg 2 continuationToken = %q, want tok-unary-leg-2", leg2ContToken)
		}
		if !leg2HasContents {
			t.Fatal("leg 2 continuation request missing request.contents")
		}
		if leg1ReqID == "" || leg2ReqID == "" || leg1ReqID == leg2ReqID {
			t.Fatalf("expected distinct fresh requestId on leg 2: leg1=%q leg2=%q", leg1ReqID, leg2ReqID)
		}
		content := ojson.GetBytesNoCopy(resp.Payload, "choices.0.message.content").String()
		if content != "Hello world!" {
			t.Fatalf("choices[0].message.content = %q, want %q (payload=%s)", content, "Hello world!", resp.Payload)
		}
		finishReason := ojson.GetBytesNoCopy(resp.Payload, "choices.0.finish_reason").String()
		if finishReason != "stop" {
			t.Fatalf("choices[0].finish_reason = %q, want stop", finishReason)
		}
		if compToks := ojson.GetBytesNoCopy(resp.Payload, "usage.completion_tokens").Int(); compToks != 10 {
			t.Fatalf("usage.completion_tokens = %d, want 10 (4+6 aggregated across legs)", compToks)
		}
	})

	t.Run("native_antigravity_passthrough_returns_leg1_continuation_untouched", func(t *testing.T) {
		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			reqCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"part1"}]},"finishReason":"CONTINUATION","continuationToken":"tok-native-unary-99"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}}}`)
		}))
		defer srv.Close()

		auth := newIssue7882Auth("new01-unary-native-passthrough", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		exec := NewAntigravityExecutor(&config.Config{})

		resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"gemini-3-flash","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         false,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if got := reqCount.Load(); got != 1 {
			t.Fatalf("upstream requests = %d, want 1 (native passthrough must not auto-continue)", got)
		}
		tok, sawCont := helps.ExtractAntigravityContinuationToken(resp.Payload)
		if !sawCont || tok != "tok-native-unary-99" {
			t.Fatalf("native response continuation = (%q, %v), want (tok-native-unary-99, true); payload=%s", tok, sawCont, resp.Payload)
		}
		callerScope := cliproxysession.AntigravityContinuationCallerScope("", nil, nil)
		if authID, ok, errLookup := cliproxysession.AntigravityContinuationAuth(context.Background(), callerScope, "tok-native-unary-99"); errLookup != nil || !ok || authID != auth.ID {
			t.Fatalf("AntigravityContinuationAuth() = (%q, %v, %v), want (%q, true, nil)", authID, ok, errLookup, auth.ID)
		}
	})

	t.Run("non_native_leg2_budget_exhausted_converts_to_synthetic_max_tokens", func(t *testing.T) {
		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			n := reqCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = io.WriteString(w, `{"response":{"responseId":"resp-budget-1","modelVersion":"gemini-3-flash","candidates":[{"content":{"role":"model","parts":[{"text":"partial unary text"}]},"finishReason":"CONTINUATION","continuationToken":"tok-unary-budget-1"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"totalTokenCount":17}}}`)
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"max_output_tokens has already been exhausted"}}`)
		}))
		defer srv.Close()

		auth := newIssue7882Auth("new01-unary-budget-exhausted", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		exec := NewAntigravityExecutor(&config.Config{})

		resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"long output"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         false,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v, want synthetic MAX_TOKENS success", errExec)
		}
		if got := reqCount.Load(); got != 2 {
			t.Fatalf("upstream requests = %d, want 2", got)
		}
		if content := ojson.GetBytesNoCopy(resp.Payload, "choices.0.message.content").String(); content != "partial unary text" {
			t.Fatalf("choices[0].message.content = %q, want %q", content, "partial unary text")
		}
		if finishReason := ojson.GetBytesNoCopy(resp.Payload, "choices.0.finish_reason").String(); finishReason != "length" {
			t.Fatalf("choices[0].finish_reason = %q, want length (MAX_TOKENS)", finishReason)
		}
	})

	t.Run("snake_case thought-only continuation with explicit budget exhaustion", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
			denial bool
		}{
			{name: "http", status: http.StatusBadRequest, body: `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"max_output_tokens has already been exhausted"}}`},
			{name: "in_band", status: http.StatusOK, body: `{"error":{"code":3,"status":"INVALID_ARGUMENT","message":"max_output_tokens has already been exhausted"}}`},
			{name: "strict_denial", status: http.StatusBadRequest, body: `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"max_output_tokens has already been exhausted","details":[{"reason":"AI_POLICY_REQUIRED"}]}}`, denial: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var reqCount atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "application/json")
					if reqCount.Add(1) == 1 {
						_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"analysis"}]},"finishReason":"","finish_reason":"CONTINUATION","continuation_token":"tok-snake-budget"}]}}`)
						return
					}
					if token := ojson.GetBytesNoCopy(body, "request.continuationToken").String(); token != "tok-snake-budget" {
						t.Errorf("leg 2 continuation token = %q", token)
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}))
				t.Cleanup(srv.Close)
				auth := newIssue7882Auth("unary-snake-thought-"+tc.name, srv.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
				exec := NewAntigravityExecutor(&config.Config{})
				resp, errExec := exec.Execute(t.Context(), auth, cliproxyexecutor.Request{
					Model:   model,
					Payload: []byte(`{"messages":[{"role":"user","content":"continue"}]}`),
				}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
				if got := reqCount.Load(); got != 2 {
					t.Fatalf("upstream requests = %d, want 2", got)
				}
				if tc.denial {
					if errExec == nil {
						t.Fatal("structured policy denial was converted into a successful completion")
					}
					return
				}
				if errExec != nil {
					t.Fatalf("Execute() = %v, want synthetic MAX_TOKENS", errExec)
				}
				if reason := ojson.GetBytesNoCopy(resp.Payload, "choices.0.finish_reason").String(); reason != "length" {
					t.Fatalf("finish_reason = %q, want length; payload=%s", reason, resp.Payload)
				}
				if content := ojson.GetBytesNoCopy(resp.Payload, "choices.0.message.content").String(); content != "" {
					t.Fatalf("thought became visible output: %q", content)
				}
			})
		}
	})

	t.Run("non_native_continuation_without_token_returns_502", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]},"finishReason":"CONTINUATION"}]}}`)
		}))
		defer srv.Close()

		auth := newIssue7882Auth("new01-unary-missing-tok", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		exec := NewAntigravityExecutor(&config.Config{})

		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"hi"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         false,
		})
		if errExec == nil {
			t.Fatal("Execute() error = nil, want 502 error when CONTINUATION omits continuationToken")
		}
		var se statusErr
		if !errors.As(errExec, &se) || se.code != http.StatusBadGateway {
			t.Fatalf("Execute() error = %#v, want 502 statusErr", errExec)
		}
	})

	t.Run("buildContinuationV1InternalRequest_honors_fallbackStream_path", func(t *testing.T) {
		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("new01-unary-ccpa-path", "https://daily-cloudcode-pa.googleapis.com")
		baseDoc := ojson.NewDoc([]byte(`{"project":"proj-1","model":"gemini-3-flash","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`))

		for _, tc := range []struct {
			name     string
			stream   bool
			wantPath string
		}{
			{name: "unary_generateContent", stream: false, wantPath: antigravityGeneratePath},
			{name: "stream_streamGenerateContent", stream: true, wantPath: antigravityStreamPath},
		} {
			t.Run(tc.name, func(t *testing.T) {
				built := antigravityBuiltRequest{
					fallbackBaseURL:         "https://daily-cloudcode-pa.googleapis.com",
					fallbackToken:           "ccpa-access-tok",
					fallbackUnfinalizedBase: baseDoc.Bytes(),
					fallbackStream:          tc.stream,
				}
				httpReq, _, _, errCont := exec.buildContinuationV1InternalRequest(
					context.Background(),
					auth,
					built,
					baseDoc,
					"cont-tok-path-check",
					model,
				)
				if errCont != nil {
					t.Fatalf("buildContinuationV1InternalRequest() error = %v", errCont)
				}
				if httpReq == nil || httpReq.URL == nil || httpReq.URL.Path != tc.wantPath {
					t.Fatalf("httpReq.URL.Path = %q, want %q", httpReq.URL.Path, tc.wantPath)
				}
			})
		}
	})

	t.Run("cumulative_byte_budget_fails_502_when_sum_of_legal_legs_exceeds_cap", func(t *testing.T) {
		leg1Body := `{"response":{"responseId":"resp-cap-1","modelVersion":"gemini-3-flash","candidates":[{"content":{"role":"model","parts":[{"text":"` + strings.Repeat("a", 80) + `"}]},"finishReason":"CONTINUATION","continuationToken":"tok-cap-leg-2"}]}}`
		leg2Body := `{"response":{"responseId":"resp-cap-1","modelVersion":"gemini-3-flash","candidates":[{"content":{"role":"model","parts":[{"text":"` + strings.Repeat("b", 80) + `"}]},"finishReason":"STOP"}]}}`
		maxIndividual := max(len(leg1Body), len(leg2Body))
		// Cap is strictly larger than each individual leg, yet strictly smaller than leg1 + leg2.
		testCap := int64(maxIndividual + 32)
		if int64(len(leg1Body)+len(leg2Body)) <= testCap {
			t.Fatalf("test fixture invalid: len(leg1)=%d len(leg2)=%d cap=%d", len(leg1Body), len(leg2Body), testCap)
		}

		prevCap := antigravityUnaryMaxTotalResponseBytes
		antigravityUnaryMaxTotalResponseBytes = testCap
		t.Cleanup(func() {
			antigravityUnaryMaxTotalResponseBytes = prevCap
		})

		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			n := reqCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = io.WriteString(w, leg1Body)
				return
			}
			_, _ = io.WriteString(w, leg2Body)
		}))
		defer srv.Close()

		auth := newIssue7882Auth("new01-unary-cum-cap", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		exec := NewAntigravityExecutor(&config.Config{})

		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"cap test"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         false,
		})
		if errExec == nil {
			t.Fatal("Execute() error = nil, want 502 error when cumulative continuation bytes exceed cap")
		}
		var se statusErr
		if !errors.As(errExec, &se) || se.code != http.StatusBadGateway {
			t.Fatalf("Execute() error = %#v, want 502 statusErr", errExec)
		}
		if got := reqCount.Load(); got != 2 {
			t.Fatalf("upstream requests = %d, want 2", got)
		}
	})

	t.Run("leg2_http_200_empty_or_malformed_body_returns_502_instead_of_truncating", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			leg2Body string
		}{
			{name: "empty_body", leg2Body: ""},
			{name: "malformed_json", leg2Body: `{"response":{"candidates":[{"content":{"role":"model"`},
			{name: "missing_candidates", leg2Body: `{"response":{}}`},
			{name: "empty_candidate_object", leg2Body: `{"response":{"candidates":[{}]}}`},
			{name: "empty_parts_without_finish_reason", leg2Body: `{"response":{"candidates":[{"content":{"role":"model","parts":[]}}]}}`},
			{name: "null_first_candidate_with_valid_second", leg2Body: `{"response":{"candidates":[null,{"finishReason":"STOP"}]}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var reqCount atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					n := reqCount.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if n == 1 {
						_, _ = io.WriteString(w, `{"response":{"responseId":"resp-bad-leg2","modelVersion":"gemini-3-flash","candidates":[{"content":{"role":"model","parts":[{"text":"partial leg1"}]},"finishReason":"CONTINUATION","continuationToken":"tok-bad-leg2"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14}}}`)
						return
					}
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, tc.leg2Body)
				}))
				defer srv.Close()

				auth := newIssue7882Auth("new01-unary-bad-leg2-"+tc.name, srv.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
				exec := NewAntigravityExecutor(&config.Config{})

				_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
					Model:   model,
					Payload: []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"hi"}]}`),
				}, cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatOpenAI,
					ResponseFormat: sdktranslator.FormatOpenAI,
					Stream:         false,
				})
				if errExec == nil {
					t.Fatalf("Execute() error = nil for %s, want 502 error", tc.name)
				}
				var se statusErr
				if !errors.As(errExec, &se) || se.code != http.StatusBadGateway {
					t.Fatalf("Execute() error = %#v, want 502 statusErr", errExec)
				}
				if got := reqCount.Load(); got != 2 {
					t.Fatalf("upstream requests = %d, want 2", got)
				}
			})
		}
	})

	t.Run("leg2_missing_continuation_token_publishes_accumulated_leg1_plus_leg2_usage", func(t *testing.T) {
		const authID = "new01-unary-leg2-missing-tok-usage"
		plugin := &captureAntigravityUnaryUsagePlugin{
			authID:  authID,
			records: make(chan usage.Record, 4),
		}
		usage.RegisterPlugin(plugin)

		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			n := reqCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = io.WriteString(w, `{"response":{"responseId":"resp-miss-tok","modelVersion":"gemini-3-flash","candidates":[{"content":{"role":"model","parts":[{"text":"leg1 "}]},"finishReason":"CONTINUATION","continuationToken":"tok-miss-leg2"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4,"totalTokenCount":14}}}`)
				return
			}
			_, _ = io.WriteString(w, `{"response":{"responseId":"resp-miss-tok","modelVersion":"gemini-3-flash","candidates":[{"content":{"role":"model","parts":[{"text":"leg2"}]},"finishReason":"CONTINUATION"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":6,"totalTokenCount":16}}}`)
		}))
		defer srv.Close()

		auth := newIssue7882Auth(authID, srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		exec := NewAntigravityExecutor(&config.Config{})

		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"missing token leg2"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         false,
		})
		if errExec == nil {
			t.Fatal("Execute() error = nil, want 502 error")
		}
		var se statusErr
		if !errors.As(errExec, &se) || se.code != http.StatusBadGateway {
			t.Fatalf("Execute() error = %#v, want 502 statusErr", errExec)
		}

		select {
		case rec := <-plugin.records:
			if !rec.Failed {
				t.Fatalf("usage record Failed = false, want true")
			}
			if rec.Detail.InputTokens != 10 {
				t.Fatalf("usage Detail.InputTokens = %d, want 10", rec.Detail.InputTokens)
			}
			if rec.Detail.OutputTokens != 10 {
				t.Fatalf("usage Detail.OutputTokens = %d, want 10 (leg1 4 + leg2 6)", rec.Detail.OutputTokens)
			}
			if rec.Detail.TotalTokens != 20 {
				t.Fatalf("usage Detail.TotalTokens = %d, want 20 (10 + 10)", rec.Detail.TotalTokens)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for published failure usage record")
		}
	})

	t.Run("convertStreamChunksToNonStream_preserves_citation_safety_grounding_and_logprobs_across_legs", func(t *testing.T) {
		exec := &AntigravityExecutor{}
		chunks := [][]byte{
			[]byte(`{"response":{"responseId":"resp-meta-1","modelVersion":"gemini-3-flash","candidates":[{"content":{"role":"model","parts":[{"text":"First "}]},"citationMetadata":{"citationSources":[{"startIndex":0,"endIndex":6,"uri":"https://example.com/source"}]},"safetyRatings":[{"category":"HARM_CATEGORY_HATE_SPEECH","probability":"NEGLIGIBLE"}],"groundingMetadata":{"webSearchQueries":["antigravity"]},"logprobsResult":{"chosenCandidates":[{"token":"First","logProbability":-0.1}]}}]}}`),
			[]byte(`{"response":{"responseId":"resp-meta-1","modelVersion":"gemini-3-flash","candidates":[{"content":{"role":"model","parts":[{"text":"Second"}]},"finishReason":"STOP","safetyRatings":[],"groundingMetadata":{}}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":4,"totalTokenCount":12}}}`),
		}

		merged := exec.convertStreamChunksToNonStream(chunks)
		if got := ojson.GetBytesNoCopy(merged, "response.candidates.0.citationMetadata.citationSources.0.uri").String(); got != "https://example.com/source" {
			t.Fatalf("citationMetadata lost across legs: got %q (merged=%s)", got, merged)
		}
		if got := ojson.GetBytesNoCopy(merged, "response.candidates.0.safetyRatings.0.category").String(); got != "HARM_CATEGORY_HATE_SPEECH" {
			t.Fatalf("safetyRatings overwritten by empty leg2 array: got %q (merged=%s)", got, merged)
		}
		if got := ojson.GetBytesNoCopy(merged, "response.candidates.0.groundingMetadata.webSearchQueries.0").String(); got != "antigravity" {
			t.Fatalf("groundingMetadata overwritten by empty leg2 object: got %q (merged=%s)", got, merged)
		}
		if got := ojson.GetBytesNoCopy(merged, "response.candidates.0.logprobsResult.chosenCandidates.0.token").String(); got != "First" {
			t.Fatalf("logprobsResult lost across legs: got %q (merged=%s)", got, merged)
		}
	})

	t.Run("validateAntigravityUnaryContinuationLegPayload_distinguishes_finish_only_from_empty_candidate", func(t *testing.T) {
		if errEmpty := validateAntigravityUnaryContinuationLegPayload([]byte(`{"response":{"candidates":[{}]}}`)); errEmpty == nil {
			t.Fatal("expected 502 error for empty candidate object, got nil")
		} else {
			var se statusErr
			if !errors.As(errEmpty, &se) || se.code != http.StatusBadGateway {
				t.Fatalf("empty candidate error = %#v, want 502 statusErr", errEmpty)
			}
		}
		if errFinish := validateAntigravityUnaryContinuationLegPayload([]byte(`{"response":{"candidates":[{"finishReason":"STOP"}]}}`)); errFinish != nil {
			t.Fatalf("expected finish-only camelCase candidate to be valid, got %v", errFinish)
		}
		if errFinishSnake := validateAntigravityUnaryContinuationLegPayload([]byte(`{"response":{"candidates":[{"finish_reason":"STOP"}]}}`)); errFinishSnake != nil {
			t.Fatalf("expected finish-only snake_case candidate to be valid, got %v", errFinishSnake)
		}
		if errNullFirst := validateAntigravityUnaryContinuationLegPayload([]byte(`{"response":{"candidates":[null,{"finishReason":"STOP"}]}}`)); errNullFirst == nil {
			t.Fatal("expected 502 error when candidates[0] is null even if candidates[1] has finishReason, got nil")
		} else {
			var se statusErr
			if !errors.As(errNullFirst, &se) || se.code != http.StatusBadGateway {
				t.Fatalf("null candidates[0] error = %#v, want 502 statusErr", errNullFirst)
			}
		}
	})

	t.Run("validateAntigravityUnaryContinuationLegPayload_excludes_non_meaningful_finish_reasons", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			payload string
			wantErr bool
		}{
			{name: "camel_unspecified", payload: `{"response":{"candidates":[{"finishReason":"FINISH_REASON_UNSPECIFIED"}]}}`, wantErr: true},
			{name: "camel_unspecified_lower", payload: `{"response":{"candidates":[{"finishReason":"  finish_reason_unspecified  "}]}}`, wantErr: true},
			{name: "snake_unspecified", payload: `{"response":{"candidates":[{"finish_reason":"FINISH_REASON_UNSPECIFIED"}]}}`, wantErr: true},
			{name: "camel_zero_string", payload: `{"response":{"candidates":[{"finishReason":"0"}]}}`, wantErr: true},
			{name: "snake_zero_string", payload: `{"response":{"candidates":[{"finish_reason":" 0 "}]}}`, wantErr: true},
			{name: "camel_continuation", payload: `{"response":{"candidates":[{"finishReason":"CONTINUATION"}]}}`, wantErr: true},
			{name: "snake_continuation", payload: `{"response":{"candidates":[{"finish_reason":"continuation"}]}}`, wantErr: true},
			{name: "unspecified_with_parts", payload: `{"response":{"candidates":[{"finishReason":"FINISH_REASON_UNSPECIFIED","content":{"parts":[{"text":"ok"}]}}]}}`, wantErr: false},
			{name: "continuation_with_parts", payload: `{"response":{"candidates":[{"finishReason":"CONTINUATION","continuationToken":"tok-next","content":{"parts":[{"text":"chunk"}]}}]}}`, wantErr: false},
			{name: "unspecified_camel_with_terminal_snake", payload: `{"response":{"candidates":[{"finishReason":"FINISH_REASON_UNSPECIFIED","finish_reason":"STOP"}]}}`, wantErr: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				errValidate := validateAntigravityUnaryContinuationLegPayload([]byte(tc.payload))
				if tc.wantErr {
					if errValidate == nil {
						t.Fatalf("expected 502 error for payload %s, got nil", tc.payload)
					}
					var se statusErr
					if !errors.As(errValidate, &se) || se.code != http.StatusBadGateway {
						t.Fatalf("error = %#v, want 502 statusErr", errValidate)
					}
					return
				}
				if errValidate != nil {
					t.Fatalf("unexpected error for payload %s: %v", tc.payload, errValidate)
				}
			})
		}
	})

	t.Run("validateAntigravityUnaryContinuationLegPayload_falls_back_when_response_candidates_is_null", func(t *testing.T) {
		if errNullFallback := validateAntigravityUnaryContinuationLegPayload([]byte(`{"response":{"candidates":null},"candidates":[{"finishReason":"STOP"}]}`)); errNullFallback != nil {
			t.Fatalf("expected fallback to top-level candidates when response.candidates is null, got %v", errNullFallback)
		}
		if errObjFallback := validateAntigravityUnaryContinuationLegPayload([]byte(`{"response":{"candidates":{}},"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`)); errObjFallback != nil {
			t.Fatalf("expected fallback to top-level candidates when response.candidates is not an array, got %v", errObjFallback)
		}
		if errEmptyArray := validateAntigravityUnaryContinuationLegPayload([]byte(`{"response":{"candidates":[]},"candidates":[{"finishReason":"STOP"}]}`)); errEmptyArray == nil {
			t.Fatal("expected 502 error when response.candidates is an empty array, got nil")
		} else {
			var se statusErr
			if !errors.As(errEmptyArray, &se) || se.code != http.StatusBadGateway {
				t.Fatalf("empty response.candidates error = %#v, want 502 statusErr", errEmptyArray)
			}
		}
		if errNullNoTop := validateAntigravityUnaryContinuationLegPayload([]byte(`{"response":{"candidates":null}}`)); errNullNoTop == nil {
			t.Fatal("expected 502 error when response.candidates is null and top-level candidates is missing, got nil")
		} else {
			var se statusErr
			if !errors.As(errNullNoTop, &se) || se.code != http.StatusBadGateway {
				t.Fatalf("null response.candidates without fallback error = %#v, want 502 statusErr", errNullNoTop)
			}
		}
	})

	t.Run("non_native_leg2_null_response_candidates_falls_back_and_merges_top_level_candidates", func(t *testing.T) {
		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			n := reqCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_, _ = io.WriteString(w, `{"response":{"responseId":"resp-null-fallback","modelVersion":"gemini-3-flash","candidates":[{"content":{"role":"model","parts":[{"text":"A"}]},"finishReason":"CONTINUATION","continuationToken":"tok-null-fallback-2"}]},"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11}}`)
				return
			}
			_, _ = io.WriteString(w, `{"response":{"candidates":null},"candidates":[{"content":{"role":"model","parts":[{"text":"B"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}}`)
		}))
		defer srv.Close()

		auth := newIssue7882Auth("issue8757-unary-null-fallback", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		exec := NewAntigravityExecutor(&config.Config{})

		resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"gemini-3-flash","messages":[{"role":"user","content":"say AB"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatOpenAI,
			Stream:         false,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if got := reqCount.Load(); got != 2 {
			t.Fatalf("upstream requests = %d, want 2", got)
		}
		if content := ojson.GetBytesNoCopy(resp.Payload, "choices.0.message.content").String(); content != "AB" {
			t.Fatalf("choices[0].message.content = %q, want %q (payload=%s)", content, "AB", resp.Payload)
		}
		if finishReason := ojson.GetBytesNoCopy(resp.Payload, "choices.0.finish_reason").String(); finishReason != "stop" {
			t.Fatalf("choices[0].finish_reason = %q, want %q (payload=%s)", finishReason, "stop", resp.Payload)
		}
		if compToks := ojson.GetBytesNoCopy(resp.Payload, "usage.completion_tokens").Int(); compToks != 3 {
			t.Fatalf("usage.completion_tokens = %d, want 3 (1+2 aggregated across legs)", compToks)
		}
	})

	t.Run("convertStreamChunksToNonStream_merges_citationMetadata_arrays_across_legs", func(t *testing.T) {
		exec := &AntigravityExecutor{}
		chunks := [][]byte{
			[]byte(`{"response":{"responseId":"resp-cite-merge","modelVersion":"gemini-3-flash","candidates":[{"content":{"role":"model","parts":[{"text":"Leg 1 "}]},"citationMetadata":{"citations":[{"startIndex":0,"endIndex":6,"uri":"https://example.com/a","title":"Citation A"}],"citationSources":[{"startIndex":0,"endIndex":6,"uri":"https://example.com/src-a"}]}}]}}`),
			[]byte(`{"response":{"responseId":"resp-cite-merge","modelVersion":"gemini-3-flash","candidates":[{"content":{"role":"model","parts":[{"text":"Leg 2"}]},"finishReason":"STOP","citationMetadata":{"citations":[{"startIndex":0,"endIndex":6,"uri":"https://example.com/a","title":"Citation A"},{"startIndex":6,"endIndex":11,"uri":"https://example.com/b","title":"Citation B"}],"citationSources":[{"startIndex":6,"endIndex":11,"uri":"https://example.com/src-b"}]}}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":6,"totalTokenCount":14}}}`),
		}

		merged := exec.convertStreamChunksToNonStream(chunks)
		citations := ojson.GetBytesNoCopy(merged, "response.candidates.0.citationMetadata.citations")
		if got := citations.Get("0.uri").String(); got != "https://example.com/a" {
			t.Fatalf("citations[0].uri = %q, want https://example.com/a (merged=%s)", got, merged)
		}
		if got := citations.Get("1.uri").String(); got != "https://example.com/b" {
			t.Fatalf("citations[1].uri = %q, want https://example.com/b (merged=%s)", got, merged)
		}
		if citations.Get("2").Exists() {
			t.Fatalf("expected duplicate citation A to be deduplicated, got extra element: %s", citations.Raw)
		}

		sources := ojson.GetBytesNoCopy(merged, "response.candidates.0.citationMetadata.citationSources")
		if got := sources.Get("0.uri").String(); got != "https://example.com/src-a" {
			t.Fatalf("citationSources[0].uri = %q, want https://example.com/src-a (merged=%s)", got, merged)
		}
		if got := sources.Get("1.uri").String(); got != "https://example.com/src-b" {
			t.Fatalf("citationSources[1].uri = %q, want https://example.com/src-b (merged=%s)", got, merged)
		}
		if sources.Get("2").Exists() {
			t.Fatalf("unexpected third citationSource: %s", sources.Raw)
		}
	})
}

type captureAntigravityUnaryUsagePlugin struct {
	authID  string
	records chan usage.Record
}

func (p *captureAntigravityUnaryUsagePlugin) HandleUsage(_ context.Context, record usage.Record) {
	if p == nil || record.AuthID != p.authID {
		return
	}
	select {
	case p.records <- record:
	default:
	}
}

func TestAntigravityExecuteClaudeNonStreamNativeContinuationPassthrough(t *testing.T) {
	t.Run("native_format_antigravity_claude_preserves_continuation_and_pins_auth", func(t *testing.T) {
		const (
			model = "claude-sonnet-4-6"
			token = "tok-claude-ns-native-1"
		)
		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			reqCount.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: "+`{"response":{"responseId":"resp-claude-ns-1","modelVersion":"`+model+`","candidates":[{"content":{"role":"model","parts":[{"text":"partial claude output"}]},"finishReason":"CONTINUATION","continuationToken":"`+token+`"}],"usageMetadata":{"promptTokenCount":15,"candidatesTokenCount":7,"totalTokenCount":22}}}`+"\n\n")
		}))
		defer srv.Close()

		auth := newIssue7882Auth("issue8701-claude-native-passthrough", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		exec := NewAntigravityExecutor(&config.Config{})

		resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"` + model + `","request":{"contents":[{"role":"user","parts":[{"text":"continue me"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         false,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if got := reqCount.Load(); got != 1 {
			t.Fatalf("upstream requests = %d, want 1 (native passthrough must not auto-continue)", got)
		}
		gotTok, sawCont := helps.ExtractAntigravityContinuationToken(resp.Payload)
		if !sawCont || gotTok != token {
			t.Fatalf("ExtractAntigravityContinuationToken() = (%q, %v), want (%q, true); payload=%s", gotTok, sawCont, token, resp.Payload)
		}
		callerScope := cliproxysession.AntigravityContinuationCallerScope("", nil, nil)
		if authID, ok, errLookup := cliproxysession.AntigravityContinuationAuth(context.Background(), callerScope, token); errLookup != nil || !ok || authID != auth.ID {
			t.Fatalf("AntigravityContinuationAuth() = (%q, %v, %v), want (%q, true, nil)", authID, ok, errLookup, auth.ID)
		}
	})

	t.Run("native_format_gemini_preserves_continuation_across_split_chunks_and_pins_auth", func(t *testing.T) {
		const (
			model = "gemini-3-pro"
			token = "tok-gemini3pro-ns-split-1"
		)
		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			reqCount.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: "+`{"response":{"responseId":"resp-g3p-split-1","modelVersion":"`+model+`","candidates":[{"content":{"role":"model","parts":[{"text":"split chunk 1"}]},"continuation_token":"`+token+`"}]}}`+"\n\n")
			_, _ = io.WriteString(w, "data: "+`{"response":{"responseId":"resp-g3p-split-1","modelVersion":"`+model+`","candidates":[{"content":{"role":"model","parts":[{"text":" and 2"}]},"finishReason":"CONTINUATION"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":6,"totalTokenCount":16}}}`+"\n\n")
		}))
		defer srv.Close()

		auth := newIssue7882Auth("issue8701-gemini3pro-split", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		exec := NewAntigravityExecutor(&config.Config{})

		resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"continue gemini"}]}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatGemini,
			ResponseFormat: sdktranslator.FormatGemini,
			Stream:         false,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if got := reqCount.Load(); got != 1 {
			t.Fatalf("upstream requests = %d, want 1 (native passthrough must not auto-continue)", got)
		}
		gotTok, sawCont := helps.ExtractAntigravityContinuationToken(resp.Payload)
		if !sawCont || gotTok != token {
			t.Fatalf("ExtractAntigravityContinuationToken() = (%q, %v), want (%q, true); payload=%s", gotTok, sawCont, token, resp.Payload)
		}
		callerScope := cliproxysession.AntigravityContinuationCallerScope("", nil, nil)
		if authID, ok, errLookup := cliproxysession.AntigravityContinuationAuth(context.Background(), callerScope, token); errLookup != nil || !ok || authID != auth.ID {
			t.Fatalf("AntigravityContinuationAuth() = (%q, %v, %v), want (%q, true, nil)", authID, ok, errLookup, auth.ID)
		}
	})

	t.Run("native_gemini3pro_unary_continuation_replay_handoff", func(t *testing.T) {
		const (
			model     = "gemini-3-pro"
			sessionID = "issue8701-g3p-unary-replay-sess"
			token     = "tok-g3p-unary-replay-1"
			sig1      = "sig-g3p-unary-leg1-8701"
		)
		var leg2Attempt atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if ojson.GetBytesNoCopy(body, "request.continuationToken").String() == "" {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: "+`{"response":{"responseId":"resp-g3p-r1","modelVersion":"`+model+`","candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"g3p thinking","thoughtSignature":"`+sig1+`"},{"text":"g3p leg1 "}]},"finishReason":"CONTINUATION","continuationToken":"`+token+`"}],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":8,"totalTokenCount":28}}}`+"\n\n")
				return
			}
			if leg2Attempt.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"retryable client replay test"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: "+`{"response":{"responseId":"resp-g3p-r2","modelVersion":"`+model+`","candidates":[{"content":{"role":"model","parts":[{"text":"g3p leg2"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":12,"totalTokenCount":32}}}`+"\n\n")
		}))
		defer srv.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("issue8701-g3p-replay", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		auth.ID = "ag-issue8701-g3p-replay-auth"
		sigScope := antigravitySignatureOwnershipScope(auth)

		leg1Payload := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"explain gemini 3 pro"}]}`)
		leg1Opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         false,
			Headers:        http.Header{"Session-Id": {sessionID}},
		}
		leg2Opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         false,
		}
		scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
		replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, model, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, leg1Opts, leg1Payload)
		if !replayScope.valid() {
			t.Fatal("expected valid replayScope for asymmetric unary gemini-3-pro request")
		}
		internalcache.DeleteAntigravityReasoningReplayItem(replayScope.modelName, replayScope.sessionKey)

		// Leg 1: CONTINUATION preserves token, pins auth, saves pending replay, and does NOT commit prematurely.
		resp1, err1 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, leg1Opts)
		if err1 != nil {
			t.Fatalf("Leg 1 Execute() error = %v", err1)
		}
		if gotTok, sawCont := helps.ExtractAntigravityContinuationToken(resp1.Payload); !sawCont || gotTok != token {
			t.Fatalf("Leg 1 continuation = (%q, %v), want (%q, true); payload=%s", gotTok, sawCont, token, resp1.Payload)
		}
		callerScope := cliproxysession.AntigravityContinuationCallerScope("", nil, nil)
		if authID, ok, errLookup := cliproxysession.AntigravityContinuationAuth(context.Background(), callerScope, token); errLookup != nil || !ok || authID != auth.ID {
			t.Fatalf("AntigravityContinuationAuth() = (%q, %v, %v), want (%q, true, nil)", authID, ok, errLookup, auth.ID)
		}
		if items, found := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey); found && len(items) > 0 {
			t.Fatalf("Leg 1 CONTINUATION committed replay prematurely: %d items", len(items))
		}
		if pending := peekAntigravityPendingContinuationReplay(sigScope, token); pending == nil {
			t.Fatal("expected Leg 1 CONTINUATION to store pending replay state")
		}

		// Leg 2 attempt 1 fails: pending replay state must survive.
		leg2Payload := []byte(`{"model":"` + model + `","request":{"sessionId":"` + sessionID + `","continuationToken":"` + token + `"}}`)
		if _, errFail := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, leg2Opts); errFail == nil {
			t.Fatal("expected Leg 2 attempt 1 Execute() error, got nil")
		}
		if pending := peekAntigravityPendingContinuationReplay(sigScope, token); pending == nil {
			t.Fatal("expected pending replay state to survive failed Leg 2 attempt")
		}

		// Leg 2 retry succeeds with STOP: resumes and commits accumulated replay, then clears pending token.
		resp2, err2 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, leg2Opts)
		if err2 != nil {
			t.Fatalf("Leg 2 retry Execute() error = %v", err2)
		}
		if !bytes.Contains(resp2.Payload, []byte("g3p leg2")) {
			t.Fatalf("Leg 2 retry response missing text: %s", resp2.Payload)
		}
		items, found := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey)
		if !found || len(items) == 0 || !bytes.Contains(bytes.Join(items, []byte("\n")), []byte(sig1)) {
			t.Fatalf("expected Leg 2 STOP to commit replay containing %q, got found=%v items=%q", sig1, found, items)
		}
		if pending := peekAntigravityPendingContinuationReplay(sigScope, token); pending != nil {
			t.Fatal("expected pending continuation replay entry to be deleted after terminal commit")
		}
	})

	t.Run("native_gemini3pro_3leg_unary_replay_clears_all_pending_tokens", func(t *testing.T) {
		const (
			model     = "gemini-3-pro"
			sessionID = "issue8701-g3p-3leg-sess"
			tok1      = "tok-g3p-3leg-1"
			tok2      = "tok-g3p-3leg-2"
			sig1      = "sig-g3p-3leg-leg1"
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			switch ojson.GetBytesNoCopy(body, "request.continuationToken").String() {
			case "":
				_, _ = io.WriteString(w, "data: "+`{"response":{"responseId":"resp-3leg-1","modelVersion":"`+model+`","candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"think 1","thoughtSignature":"`+sig1+`"},{"text":"part 1 "}]},"finishReason":"CONTINUATION","continuationToken":"`+tok1+`"}]}}`+"\n\n")
			case tok1:
				_, _ = io.WriteString(w, "data: "+`{"response":{"responseId":"resp-3leg-2","modelVersion":"`+model+`","candidates":[{"content":{"role":"model","parts":[{"text":"part 2 "}]},"finishReason":"CONTINUATION","continuationToken":"`+tok2+`"}]}}`+"\n\n")
			case tok2:
				_, _ = io.WriteString(w, "data: "+`{"response":{"responseId":"resp-3leg-3","modelVersion":"`+model+`","candidates":[{"content":{"role":"model","parts":[{"text":"part 3"}]},"finishReason":"STOP"}]}}`+"\n\n")
			default:
				t.Errorf("unexpected continuationToken: %s", body)
			}
		}))
		defer srv.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("issue8701-g3p-3leg", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		auth.ID = "ag-issue8701-g3p-3leg-auth"
		sigScope := antigravitySignatureOwnershipScope(auth)

		leg1Payload := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"three legs"}]}`)
		leg1Opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         false,
			Headers:        http.Header{"Session-Id": {sessionID}},
		}
		legNextOpts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         false,
		}
		scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
		replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, model, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, leg1Opts, leg1Payload)
		if !replayScope.valid() {
			t.Fatal("expected valid replayScope")
		}
		internalcache.DeleteAntigravityReasoningReplayItem(replayScope.modelName, replayScope.sessionKey)

		if _, err1 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, leg1Opts); err1 != nil {
			t.Fatalf("Leg 1 Execute() error = %v", err1)
		}
		if peekAntigravityPendingContinuationReplay(sigScope, tok1) == nil {
			t.Fatal("expected pending replay after leg 1")
		}

		leg2Payload := []byte(`{"model":"` + model + `","request":{"sessionId":"` + sessionID + `","continuationToken":"` + tok1 + `"}}`)
		resp2, err2 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, legNextOpts)
		if err2 != nil {
			t.Fatalf("Leg 2 Execute() error = %v", err2)
		}
		if gotTok, sawCont := helps.ExtractAntigravityContinuationToken(resp2.Payload); !sawCont || gotTok != tok2 {
			t.Fatalf("Leg 2 continuation = (%q, %v), want (%q, true)", gotTok, sawCont, tok2)
		}
		if peekAntigravityPendingContinuationReplay(sigScope, tok2) == nil {
			t.Fatal("expected pending replay after leg 2")
		}

		leg3Payload := []byte(`{"model":"` + model + `","request":{"sessionId":"` + sessionID + `","continuationToken":"` + tok2 + `"}}`)
		if _, err3 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg3Payload}, legNextOpts); err3 != nil {
			t.Fatalf("Leg 3 Execute() error = %v", err3)
		}
		items, found := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey)
		if !found || len(items) == 0 || !bytes.Contains(bytes.Join(items, []byte("\n")), []byte(sig1)) {
			t.Fatalf("expected Leg 3 STOP to commit replay containing %q, got found=%v items=%q", sig1, found, items)
		}
		if peekAntigravityPendingContinuationReplay(sigScope, tok1) != nil || peekAntigravityPendingContinuationReplay(sigScope, tok2) != nil {
			t.Fatal("expected all pending continuation replay tokens to be cleared after terminal leg 3 commit")
		}
	})

	t.Run("native_gemini3pro_usage_only_leg2_preserves_pending_replay_for_retry", func(t *testing.T) {
		const (
			model     = "gemini-3-pro"
			sessionID = "issue8701-g3p-usage-only-leg2-sess"
			token     = "tok-g3p-usage-only-leg2-1"
			sig1      = "sig-g3p-usage-only-leg1"
		)
		var leg2Attempt atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if ojson.GetBytesNoCopy(body, "request.continuationToken").String() == "" {
				_, _ = io.WriteString(w, "data: "+`{"response":{"responseId":"resp-usage-only-1","modelVersion":"`+model+`","candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"think leg1","thoughtSignature":"`+sig1+`"},{"text":"leg1 text"}]},"finishReason":"CONTINUATION","continuationToken":"`+token+`"}]}}`+"\n\n")
				return
			}
			if leg2Attempt.Add(1) == 1 {
				// Usage-only SSE frame with no candidates and no terminal finishReason.
				_, _ = io.WriteString(w, "data: "+`{"response":{"responseId":"resp-usage-only-2a","modelVersion":"`+model+`","usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":0,"totalTokenCount":20}}}`+"\n\n")
				return
			}
			_, _ = io.WriteString(w, "data: "+`{"response":{"responseId":"resp-usage-only-2b","modelVersion":"`+model+`","candidates":[{"content":{"role":"model","parts":[{"text":"leg2 retry text"}]},"finishReason":"STOP"}]}}`+"\n\n")
		}))
		defer srv.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("issue8701-g3p-usage-only", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		auth.ID = "ag-issue8701-g3p-usage-only-auth"
		sigScope := antigravitySignatureOwnershipScope(auth)

		leg1Payload := []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"usage only leg 2"}]}`)
		leg1Opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         false,
			Headers:        http.Header{"Session-Id": {sessionID}},
		}
		leg2Opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         false,
		}
		scopeCtx := internalcache.WithSignatureCacheScope(context.Background(), antigravitySignatureCacheScope(auth))
		replayScope := antigravityReasoningReplayScopeFromRequest(scopeCtx, model, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, leg1Opts, leg1Payload)
		if !replayScope.valid() {
			t.Fatal("expected valid replayScope")
		}
		internalcache.DeleteAntigravityReasoningReplayItem(replayScope.modelName, replayScope.sessionKey)

		if _, err1 := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg1Payload}, leg1Opts); err1 != nil {
			t.Fatalf("Leg 1 Execute() error = %v", err1)
		}
		if peekAntigravityPendingContinuationReplay(sigScope, token) == nil {
			t.Fatal("expected pending replay after leg 1")
		}

		// Leg 2 attempt 1 returns usageMetadata only (no candidate output, no finishReason):
		// must NOT prematurely commit or evict the pending continuation replay state.
		leg2Payload := []byte(`{"model":"` + model + `","request":{"sessionId":"` + sessionID + `","continuationToken":"` + token + `"}}`)
		if _, err2a := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, leg2Opts); err2a != nil {
			t.Fatalf("Leg 2 usage-only Execute() error = %v", err2a)
		}
		if items, found := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey); found && len(items) > 0 {
			t.Fatalf("usage-only Leg 2 committed replay prematurely: %d items", len(items))
		}
		if peekAntigravityPendingContinuationReplay(sigScope, token) == nil {
			t.Fatal("expected pending continuation replay state to remain intact after usage-only Leg 2")
		}

		// Leg 2 retry succeeds with STOP: resumes leg 1 signature, commits, and cleans up pending token.
		resp2b, err2b := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: model, Payload: leg2Payload}, leg2Opts)
		if err2b != nil {
			t.Fatalf("Leg 2 retry Execute() error = %v", err2b)
		}
		if !bytes.Contains(resp2b.Payload, []byte("leg2 retry text")) {
			t.Fatalf("Leg 2 retry response missing text: %s", resp2b.Payload)
		}
		items, found := internalcache.GetAntigravityReasoningReplayItems(replayScope.modelName, replayScope.sessionKey)
		if !found || len(items) == 0 || !bytes.Contains(bytes.Join(items, []byte("\n")), []byte(sig1)) {
			t.Fatalf("expected Leg 2 retry STOP to commit replay containing %q, got found=%v items=%q", sig1, found, items)
		}
		if peekAntigravityPendingContinuationReplay(sigScope, token) != nil {
			t.Fatal("expected pending continuation replay entry to be deleted after terminal retry commit")
		}
	})

	t.Run("native_continuation_token_prefers_camel_case_over_snake_case_consistently", func(t *testing.T) {
		const (
			model     = "gemini-3-pro"
			sessionID = "issue8701-dual-alias-sess"
			camelTok  = "tok-dual-camel-A"
			snakeTok  = "tok-dual-snake-B"
			sig1      = "sig-dual-alias-leg1"
		)
		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			reqCount.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: "+`{"response":{"responseId":"resp-dual-1","modelVersion":"`+model+`","candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"dual alias think","thoughtSignature":"`+sig1+`"},{"text":"dual alias text"}]},"finishReason":"CONTINUATION","continuationToken":"`+camelTok+`","continuation_token":"`+snakeTok+`"}]}}`+"\n\n")
		}))
		defer srv.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := newIssue7882Auth("issue8701-dual-alias", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		auth.ID = "ag-issue8701-dual-alias-auth"
		sigScope := antigravitySignatureOwnershipScope(auth)

		resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"dual alias"}]}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAI,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         false,
			Headers:        http.Header{"Session-Id": {sessionID}},
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if got := reqCount.Load(); got != 1 {
			t.Fatalf("upstream requests = %d, want 1", got)
		}
		gotTok, sawCont := helps.ExtractAntigravityContinuationToken(resp.Payload)
		if !sawCont || gotTok != camelTok {
			t.Fatalf("response continuation = (%q, %v), want (%q, true); payload=%s", gotTok, sawCont, camelTok, resp.Payload)
		}
		if ojson.GetBytesNoCopy(resp.Payload, "response.candidates.0.continuation_token").Exists() {
			t.Fatalf("expected snake_case continuation_token alias to be deleted from response: %s", resp.Payload)
		}
		callerScope := cliproxysession.AntigravityContinuationCallerScope("", nil, nil)
		if authID, ok, errLookup := cliproxysession.AntigravityContinuationAuth(context.Background(), callerScope, camelTok); errLookup != nil || !ok || authID != auth.ID {
			t.Fatalf("AntigravityContinuationAuth(%q) = (%q, %v, %v), want (%q, true, nil)", camelTok, authID, ok, errLookup, auth.ID)
		}
		if authID, ok, errLookup := cliproxysession.AntigravityContinuationAuth(context.Background(), callerScope, snakeTok); errLookup != nil || ok {
			t.Fatalf("AntigravityContinuationAuth(%q) = (%q, %v, %v), want not pinned", snakeTok, authID, ok, errLookup)
		}
		if peekAntigravityPendingContinuationReplay(sigScope, camelTok) == nil {
			t.Fatalf("expected pending replay stored under %q", camelTok)
		}
		if peekAntigravityPendingContinuationReplay(sigScope, snakeTok) != nil {
			t.Fatalf("unexpected pending replay stored under %q", snakeTok)
		}
	})

	t.Run("native_continuation_missing_token_returns_502", func(t *testing.T) {
		const model = "claude-sonnet-4-6"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: "+`{"response":{"responseId":"resp-missing-tok","modelVersion":"`+model+`","candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]},"finishReason":"CONTINUATION"}]}}`+"\n\n")
		}))
		defer srv.Close()

		auth := newIssue7882Auth("issue8701-missing-tok", srv.URL)
		t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
		exec := NewAntigravityExecutor(&config.Config{})

		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"model":"` + model + `","request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatAntigravity,
			Stream:         false,
		})
		if errExec == nil {
			t.Fatal("expected 502 error when upstream returns CONTINUATION without continuationToken, got nil")
		}
		var se statusErr
		if !errors.As(errExec, &se) || se.code != http.StatusBadGateway {
			t.Fatalf("error = %#v, want statusErr with code 502", errExec)
		}
	})
}

func TestAntigravityContinuationV1InternalSuppressedInitialPaidCredits(t *testing.T) {
	resetAntigravityAICodeCaches()
	t.Cleanup(resetAntigravityAICodeCaches)
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	t.Run("default_reinject_with_index0_filter_does_not_leak_paid_credits_on_leg2_or_leg3", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var mu sync.Mutex
		var upstreamURLs []string
		var upstreamBodies [][]byte
		var reqNum int
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-cont-paid-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			body, _ := io.ReadAll(req.Body)
			mu.Lock()
			reqNum++
			n := reqNum
			upstreamURLs = append(upstreamURLs, req.URL.String())
			upstreamBodies = append(upstreamBodies, append([]byte(nil), body...))
			mu.Unlock()
			switch n {
			case 1:
				// Leg 1 on v1alpha returns CONTINUATION token.
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"responseId":"resp-cont-8721","modelVersion":"gemini-2.5-pro","candidates":[{"content":{"role":"model","parts":[{"text":"part1"}]},"finishReason":"CONTINUATION","continuationToken":"tok-leg-2"}]}`)),
				}, nil
			case 2:
				// Leg 2 on v1internal returns another CONTINUATION token to exercise leg 3.
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"responseId":"resp-cont-8721","modelVersion":"gemini-2.5-pro","candidates":[{"content":{"role":"model","parts":[{"text":"part2"}]},"finishReason":"CONTINUATION","continuationToken":"tok-leg-3"}]}}`)),
				}, nil
			default:
				// Leg 3 on v1internal completes with STOP.
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"responseId":"resp-cont-8721","modelVersion":"gemini-2.5-pro","candidates":[{"content":{"role":"model","parts":[{"text":"part3"}]},"finishReason":"STOP"}]}}`)),
				}, nil
			}
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			Payload: config.PayloadConfig{
				Default: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
					Params: map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
				}},
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
					Params: []string{"aicode.enabledCredits.0"},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "cont-8721-default-reinject",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok-8721",
				"refresh_token": "rt-cont-8721-default-reinject",
				"project_id":    "proj-8721",
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		rawPayload := []byte(`{"model":"gemini-2.5-pro","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hello 8721"}]}]}}`)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: rawPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatOpenAI,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(upstreamBodies) != 3 {
			t.Fatalf("upstream requests = %d, want 3 (urls=%v)", len(upstreamBodies), upstreamURLs)
		}
		if ojson.GetBytesNoCopy(upstreamBodies[0], "aicode.enabledCredits").Exists() {
			t.Fatalf("leg 1 v1alpha unexpectedly emitted aicode.enabledCredits: %s", upstreamBodies[0])
		}
		for legIdx := 1; legIdx <= 2; legIdx++ {
			if got := ojson.GetBytesNoCopy(upstreamBodies[legIdx], "enabledCreditTypes"); got.Exists() {
				t.Fatalf("leg %d v1internal leaked enabledCreditTypes=%s (body=%s)", legIdx+1, got.Raw, upstreamBodies[legIdx])
			}
		}
	})

	t.Run("mixed_credits_index0_filter_preserves_non_paid_and_suppresses_paid_on_leg2_and_leg3", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var mu sync.Mutex
		var upstreamBodies [][]byte
		var reqNum int
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-cont-mixed-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			body, _ := io.ReadAll(req.Body)
			mu.Lock()
			reqNum++
			n := reqNum
			upstreamBodies = append(upstreamBodies, append([]byte(nil), body...))
			mu.Unlock()
			switch n {
			case 1:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"responseId":"resp-cont-8721-mixed","modelVersion":"gemini-2.5-pro","candidates":[{"content":{"role":"model","parts":[{"text":"part1"}]},"finishReason":"CONTINUATION","continuationToken":"tok-mixed-2"}]}`)),
				}, nil
			case 2:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"responseId":"resp-cont-8721-mixed","modelVersion":"gemini-2.5-pro","candidates":[{"content":{"role":"model","parts":[{"text":"part2"}]},"finishReason":"CONTINUATION","continuationToken":"tok-mixed-3"}]}}`)),
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"response":{"responseId":"resp-cont-8721-mixed","modelVersion":"gemini-2.5-pro","candidates":[{"content":{"role":"model","parts":[{"text":"part3"}]},"finishReason":"STOP"}]}}`)),
				}, nil
			}
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
					Params: []string{"aicode.enabledCredits.0"},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "cont-8721-mixed-credits",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok-8721-mixed",
				"refresh_token": "rt-cont-8721-mixed-credits",
				"project_id":    "proj-8721-mixed",
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		rawPayload := []byte(`{"model":"gemini-2.5-pro","enabledCreditTypes":["GOOGLE_ONE_AI",2],"request":{"contents":[{"role":"user","parts":[{"text":"hello 8721 mixed"}]}]}}`)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: rawPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatOpenAI,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(upstreamBodies) != 3 {
			t.Fatalf("upstream requests = %d, want 3", len(upstreamBodies))
		}
		if got := ojson.GetBytesNoCopy(upstreamBodies[0], "aicode.enabledCredits").Raw; got != `[2]` {
			t.Fatalf("leg 1 v1alpha aicode.enabledCredits = %s, want [2] (body=%s)", got, upstreamBodies[0])
		}
		for legIdx := 1; legIdx <= 2; legIdx++ {
			if got := ojson.GetBytesNoCopy(upstreamBodies[legIdx], "enabledCreditTypes").Raw; got != `[2]` {
				t.Fatalf("leg %d v1internal enabledCreditTypes = %s, want [2] (body=%s)", legIdx+1, got, upstreamBodies[legIdx])
			}
		}
	})

	t.Run("buildContinuationV1InternalRequest_direct_suppresses_paid_credits_and_preserves_unfinalized_base", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Default: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
					Params: map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
				}},
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
					Params: []string{"aicode.enabledCredits.0"},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := newIssue7882Auth("cont-8721-direct", "https://daily-cloudcode-pa.googleapis.com")
		rawPayload := []byte(`{"model":"gemini-2.5-pro","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		baseDoc := ojson.NewDoc(rawPayload)
		req := cliproxyexecutor.Request{Model: "gemini-2.5-pro", Payload: rawPayload}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatOpenAI}
		fin := helps.NewPayloadFinalizer(cfg, "antigravity", "gemini-2.5-pro", "antigravity", "request", rawPayload, req, opts)
		ctx := helps.WithPayloadFinalizer(context.Background(), fin)

		built := antigravityBuiltRequest{
			fallbackBaseURL:             "https://daily-cloudcode-pa.googleapis.com",
			fallbackToken:               "ccpa-tok-8721",
			fallbackUnfinalizedBase:     rawPayload,
			fallbackSuppressPaidCredits: true,
		}
		_, contPayload, ccpaBaseDoc, errCont := exec.buildContinuationV1InternalRequest(ctx, auth, built, baseDoc, "tok-direct-8721", "gemini-2.5-pro")
		if errCont != nil {
			t.Fatalf("buildContinuationV1InternalRequest() error = %v", errCont)
		}
		if got := ojson.GetBytesNoCopy(contPayload, "enabledCreditTypes"); got.Exists() {
			t.Fatalf("buildContinuationV1InternalRequest leaked enabledCreditTypes=%s (body=%s)", got.Raw, contPayload)
		}
		if ccpaBaseDoc == nil || !helps.AntigravityDocHasInitialPaidCredits(ccpaBaseDoc) {
			t.Fatalf("expected returned ccpaBaseDoc to retain unfinalized initial credits for leg 3+ parity, got %v", ccpaBaseDoc)
		}
	})

	t.Run("aicode_null_override_on_leg2_does_not_resurrect_suppressed_paid_credits", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var mu sync.Mutex
		var upstreamBodies [][]byte
		var reqNum int
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-cont-null-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			body, _ := io.ReadAll(req.Body)
			mu.Lock()
			reqNum++
			n := reqNum
			upstreamBodies = append(upstreamBodies, append([]byte(nil), body...))
			mu.Unlock()
			if n == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"responseId":"resp-cont-8721-null","modelVersion":"gemini-2.5-pro","candidates":[{"content":{"role":"model","parts":[{"text":"part1"}]},"finishReason":"CONTINUATION","continuationToken":"tok-null-2"}]}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"responseId":"resp-cont-8721-null","modelVersion":"gemini-2.5-pro","candidates":[{"content":{"role":"model","parts":[{"text":"part2"}]},"finishReason":"STOP"}]}}`)),
			}, nil
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{
						Name:     "gemini-2.5-pro",
						Protocol: "antigravity",
						NotExist: []string{"continuationToken"},
					}},
					Params: []string{"aicode.enabledCredits.0"},
				}},
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{
						Name:     "gemini-2.5-pro",
						Protocol: "antigravity",
						Exist:    []string{"continuationToken"},
					}},
					Params: map[string]any{"aicode": nil},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "cont-8721-aicode-null",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok-8721-null",
				"refresh_token": "rt-cont-8721-aicode-null",
				"project_id":    "proj-8721-null",
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		rawPayload := []byte(`{"model":"gemini-2.5-pro","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hello null override"}]}]}}`)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: rawPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatOpenAI,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(upstreamBodies) != 2 {
			t.Fatalf("upstream requests = %d, want 2", len(upstreamBodies))
		}
		if ojson.GetBytesNoCopy(upstreamBodies[0], "aicode.enabledCredits").Exists() {
			t.Fatalf("leg 1 v1alpha unexpectedly emitted aicode.enabledCredits: %s", upstreamBodies[0])
		}
		if got := ojson.GetBytesNoCopy(upstreamBodies[1], "enabledCreditTypes"); got.Exists() {
			t.Fatalf("leg 2 v1internal resurrected enabledCreditTypes=%s after aicode=null override (body=%s)", got.Raw, upstreamBodies[1])
		}
	})

	t.Run("indexed_override_on_leg2_explicitly_enabling_paid_credits_is_honored", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		var mu sync.Mutex
		var upstreamBodies [][]byte
		var reqNum int
		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://oauth2.googleapis.com/token" {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"aicode-cont-idx-ovr-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			}
			body, _ := io.ReadAll(req.Body)
			mu.Lock()
			reqNum++
			n := reqNum
			upstreamBodies = append(upstreamBodies, append([]byte(nil), body...))
			mu.Unlock()
			if n == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"responseId":"resp-cont-8721-idx","modelVersion":"gemini-2.5-pro","candidates":[{"content":{"role":"model","parts":[{"text":"part1"}]},"finishReason":"CONTINUATION","continuationToken":"tok-idx-2"}]}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"response":{"responseId":"resp-cont-8721-idx","modelVersion":"gemini-2.5-pro","candidates":[{"content":{"role":"model","parts":[{"text":"part2"}]},"finishReason":"STOP"}]}}`)),
			}, nil
		})

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha},
			Payload: config.PayloadConfig{
				Filter: []config.PayloadFilterRule{{
					Models: []config.PayloadModelRule{{
						Name:     "gemini-2.5-pro",
						Protocol: "antigravity",
						NotExist: []string{"continuationToken"},
					}},
					Params: []string{"aicode.enabledCredits.0"},
				}},
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{
						Name:     "gemini-2.5-pro",
						Protocol: "antigravity",
						Exist:    []string{"continuationToken"},
					}},
					Params: map[string]any{"enabledCreditTypes.0": "GOOGLE_ONE_AI"},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:                "cont-8721-indexed-override",
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "broad-tok-8721-idx",
				"refresh_token": "rt-cont-8721-indexed-override",
				"project_id":    "proj-8721-idx",
				"paid_tier":     "g1-pro-tier",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
		rawPayload := []byte(`{"model":"gemini-2.5-pro","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hello indexed override"}]}]}}`)
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

		_, errExec := exec.Execute(ctx, auth, cliproxyexecutor.Request{
			Model:   "gemini-2.5-pro",
			Payload: rawPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatAntigravity,
			ResponseFormat: sdktranslator.FormatOpenAI,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(upstreamBodies) != 2 {
			t.Fatalf("upstream requests = %d, want 2", len(upstreamBodies))
		}
		if ojson.GetBytesNoCopy(upstreamBodies[0], "aicode.enabledCredits").Exists() {
			t.Fatalf("leg 1 v1alpha unexpectedly emitted aicode.enabledCredits: %s", upstreamBodies[0])
		}
		if got := ojson.GetBytesNoCopy(upstreamBodies[1], "enabledCreditTypes").Raw; got != `["GOOGLE_ONE_AI"]` {
			t.Fatalf("leg 2 v1internal enabledCreditTypes = %s, want [\"GOOGLE_ONE_AI\"] (body=%s)", got, upstreamBodies[1])
		}
	})
}

func TestAntigravityStreamNonNativeStripsPlaceholderFinishReason(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reasonJSON string
	}{
		{name: "FINISH_REASON_UNSPECIFIED", reasonJSON: `"FINISH_REASON_UNSPECIFIED"`},
		{name: "string zero", reasonJSON: `"0"`},
		{name: "numeric zero", reasonJSON: `0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sseBody := strings.Join([]string{
				`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"hello "}]},"finishReason":` + tc.reasonJSON + `}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1}}}`,
				``,
				`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"world"}]}}]}}`,
				``,
				`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"!"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3}}}`,
				``,
				``,
			}, "\n")

			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sseBody)),
				}, nil
			})

			cfg := &config.Config{
				Antigravity: config.AntigravityConfig{
					PreserveStreamUsageMetadata: true,
				},
			}
			exec := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{
				ID:                "stream-placeholder-finish-" + tc.name,
				Provider:          "antigravity",
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"access_token":  "tok-placeholder-stream",
					"refresh_token": "rt-placeholder-stream",
					"project_id":    "proj-placeholder-stream",
					"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}

			origReq := []byte(`{"model":"gemini-2.5-pro","input":"hi","stream":true}`)
			ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
			res, errStream := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{
				Model:   "gemini-2.5-pro",
				Payload: origReq,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatInteractions,
				ResponseFormat:  sdktranslator.FormatInteractions,
				OriginalRequest: origReq,
				Stream:          true,
			})
			if errStream != nil {
				t.Fatalf("ExecuteStream() error = %v", errStream)
			}

			var out strings.Builder
			for chunk := range res.Chunks {
				if chunk.Err != nil {
					t.Fatalf("stream chunk error = %v", chunk.Err)
				}
				out.Write(chunk.Payload)
				out.WriteByte('\n')
			}
			joined := out.String()

			for _, wantText := range []string{`"hello "`, `"world"`, `"!"`} {
				if !strings.Contains(joined, wantText) {
					t.Fatalf("stream output missing text %s; output:\n%s", wantText, joined)
				}
			}
			completedIdx := strings.Index(joined, "interaction.completed")
			worldIdx := strings.Index(joined, `"world"`)
			bangIdx := strings.Index(joined, `"!"`)
			if completedIdx < 0 {
				t.Fatalf("stream output missing interaction.completed; output:\n%s", joined)
			}
			if completedIdx < worldIdx || completedIdx < bangIdx {
				t.Fatalf("interaction.completed emitted prematurely before subsequent content chunks (completed=%d, world=%d, bang=%d); output:\n%s", completedIdx, worldIdx, bangIdx, joined)
			}
			if gotCount := strings.Count(joined, "event: interaction.completed"); gotCount != 1 {
				t.Fatalf("event: interaction.completed count = %d, want 1; output:\n%s", gotCount, joined)
			}
			if gotDone := strings.Count(joined, "data: [DONE]"); gotDone != 1 {
				t.Fatalf("data: [DONE] count = %d, want 1; output:\n%s", gotDone, joined)
			}
		})
	}
}

func TestAntigravityUnaryReplayDoesNotCommitNonTerminalPlaceholderFinishReason(t *testing.T) {
	const model = "gemini-4-carbon-high"
	existingSig := issue4959GeminiThoughtSignature()
	incompleteSig := existingSig[:len(existingSig)-4] + "AAAA"
	if incompleteSig == existingSig {
		incompleteSig = existingSig[:len(existingSig)-4] + "BBBB"
	}

	cases := []struct {
		name      string
		useSettle bool
		body      string
	}{
		{
			name:      "settle with FINISH_REASON_UNSPECIFIED",
			useSettle: true,
			body:      `{"response":{"candidates":[{"content":{"parts":[{"text":"partial","thoughtSignature":"` + incompleteSig + `"}]},"finishReason":"FINISH_REASON_UNSPECIFIED"}]}}`,
		},
		{
			name:      "settle with string zero",
			useSettle: true,
			body:      `{"candidates":[{"content":{"parts":[{"text":"partial","thoughtSignature":"` + incompleteSig + `"}]},"finishReason":"0"}]}`,
		},
		{
			name:      "settle with numeric zero",
			useSettle: true,
			body:      `{"candidates":[{"content":{"parts":[{"text":"partial","thoughtSignature":"` + incompleteSig + `"}]},"finishReason":0}]}`,
		},
		{
			name:      "settle with snake_case finish_reason unspecified",
			useSettle: true,
			body:      `{"response":{"candidates":[{"content":{"parts":[{"text":"partial","thoughtSignature":"` + incompleteSig + `"}]},"finish_reason":"FINISH_REASON_UNSPECIFIED"}]}}`,
		},
		{
			name:      "cacheFromResponse with FINISH_REASON_UNSPECIFIED",
			useSettle: false,
			body:      `{"response":{"candidates":[{"content":{"parts":[{"text":"partial","thoughtSignature":"` + incompleteSig + `"}]},"finishReason":"FINISH_REASON_UNSPECIFIED"}]}}`,
		},
		{
			name:      "cacheFromResponse with string zero",
			useSettle: false,
			body:      `{"candidates":[{"content":{"parts":[{"text":"partial","thoughtSignature":"` + incompleteSig + `"}]},"finishReason":"0"}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessionID := "sess-p2-nonterminal-" + strings.ReplaceAll(tc.name, " ", "-")
			ctx := internalcache.WithSignatureCacheScope(context.Background(), "auth-p2-"+sessionID)
			opts := cliproxyexecutor.Options{
				SourceFormat: sdktranslator.FormatOpenAI,
				Metadata: map[string]any{
					cliproxyexecutor.CallerScopeMetadataKey: "caller-p2-" + sessionID,
				},
			}
			turn1Payload := []byte(`{"sessionId":"` + sessionID + `","request":{"contents":[{"role":"user","parts":[{"text":"turn one"}]}]}}`)
			turn2Payload := []byte(`{"sessionId":"` + sessionID + `","request":{"contents":[{"role":"user","parts":[{"text":"turn one"}]},{"role":"model","parts":[{"text":"answer one"}]},{"role":"user","parts":[{"text":"turn two"}]}]}}`)

			// Seed existing committed replay record with existingSig.
			turn1Doc := ojson.NewDoc(turn1Payload)
			scope, _, errPrep := prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx, model, cliproxyexecutor.Request{}, opts, turn1Doc)
			if errPrep != nil {
				t.Fatalf("turn 1 prepare error = %v", errPrep)
			}
			seedBody := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"answer one","thoughtSignature":"` + existingSig + `"}]},"finishReason":"STOP"}]}}`)
			cacheAntigravityReasoningReplayFromResponse(ctx, scope, turn1Doc.Bytes(), seedBody)

			// Prepare a fresh scope against the seeded cache (fresh cacheSnapshot),
			// then attempt to settle/cache an incomplete response with a non-terminal placeholder finishReason.
			retryDoc := ojson.NewDoc(turn1Payload)
			scope2, _, errPrep2 := prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx, model, cliproxyexecutor.Request{}, opts, retryDoc)
			if errPrep2 != nil {
				t.Fatalf("retry prepare error = %v", errPrep2)
			}
			if tc.useSettle {
				settleAntigravityUnaryContinuationReplay(ctx, "auth-p2-"+sessionID, "", false, false, "", scope2, retryDoc.Bytes(), []byte(tc.body))
			} else {
				cacheAntigravityReasoningReplayFromResponse(ctx, scope2, retryDoc.Bytes(), []byte(tc.body))
			}

			// Verify the existing committed replay signature was NOT overwritten by the incomplete turn.
			verifyDoc := ojson.NewDoc(turn2Payload)
			if _, _, errVerify := prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx, model, cliproxyexecutor.Request{}, opts, verifyDoc); errVerify != nil {
				t.Fatalf("verify prepare error = %v", errVerify)
			}
			if got := verifyDoc.Get("request.contents.1.parts.0.thoughtSignature").String(); got != existingSig {
				t.Fatalf("existing replay signature overwritten: got %q, want %q", got, existingSig)
			}
		})
	}

	// Verify an omitted finishReason still commits via fallback.
	t.Run("omitted finishReason still commits", func(t *testing.T) {
		sessionID := "sess-p2-omitted-finish"
		ctx := internalcache.WithSignatureCacheScope(context.Background(), "auth-p2-"+sessionID)
		opts := cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAI,
			Metadata: map[string]any{
				cliproxyexecutor.CallerScopeMetadataKey: "caller-p2-" + sessionID,
			},
		}
		turn1Payload := []byte(`{"sessionId":"` + sessionID + `","request":{"contents":[{"role":"user","parts":[{"text":"turn one"}]}]}}`)
		turn2Payload := []byte(`{"sessionId":"` + sessionID + `","request":{"contents":[{"role":"user","parts":[{"text":"turn one"}]},{"role":"model","parts":[{"text":"answer omitted"}]},{"role":"user","parts":[{"text":"turn two"}]}]}}`)

		turn1Doc := ojson.NewDoc(turn1Payload)
		scope, _, errPrep := prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx, model, cliproxyexecutor.Request{}, opts, turn1Doc)
		if errPrep != nil {
			t.Fatalf("turn 1 prepare error = %v", errPrep)
		}
		omittedBody := []byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"answer omitted","thoughtSignature":"` + existingSig + `"}]}}]}}`)
		settleAntigravityUnaryContinuationReplay(ctx, "auth-p2-"+sessionID, "", false, false, "", scope, turn1Doc.Bytes(), omittedBody)

		turn2Doc := ojson.NewDoc(turn2Payload)
		if _, _, errPrep2 := prepareAntigravityGeminiReasoningReplayPayloadDoc(ctx, model, cliproxyexecutor.Request{}, opts, turn2Doc); errPrep2 != nil {
			t.Fatalf("turn 2 prepare error = %v", errPrep2)
		}
		if got := turn2Doc.Get("request.contents.1.parts.0.thoughtSignature").String(); got != existingSig {
			t.Fatalf("omitted finishReason replay signature = %q, want %q", got, existingSig)
		}
	})
}

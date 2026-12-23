package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityNanoBanana3_GeminiAPI(t *testing.T) {
	const (
		modelID     = "gemini-nano-banana-3"
		imageData   = "UE5HX0RBVEE="
		thoughtSig  = "EjQKDg=="
		subagentSys = "You are a subagent invoked by the parent agent."
	)

	var (
		mu             sync.Mutex
		capturedPaths  []string
		capturedBodies [][]byte
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read upstream body: %v", errRead)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		capturedPaths = append(capturedPaths, r.URL.Path)
		capturedBodies = append(capturedBodies, raw)
		mu.Unlock()

		sseFrame := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"Composing layers."},{"inlineData":{"mimeType":"image/png","data":"` + imageData + `"},"thoughtSignature":"` + thoughtSig + `"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":40,"thoughtsTokenCount":8,"totalTokenCount":60},"modelVersion":"` + modelID + `","responseId":"resp_ag_nb3"}}` + "\n\n"
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseFrame)
	}))
	defer upstream.Close()

	cfg := &config.Config{}
	cfg.Payload.Override = []config.PayloadRule{
		{
			Models: []config.PayloadModelRule{{Name: modelID, Protocol: "antigravity"}},
			Params: map[string]any{"generationConfig.imageConfig.imageSize": "4K"},
		},
	}

	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:       "antigravity-nb3-test-auth",
		Provider: "antigravity",
		Status:   cliproxyauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "token-nb3",
			"refresh_token": "refresh-nb3",
			"project_id":    "project-nb3",
			"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
		},
		Attributes: map[string]string{
			"base_url": upstream.URL,
		},
	}

	geminiPayload := []byte(`{
		"systemInstruction": {"parts": [{"text": "` + subagentSys + `"}]},
		"contents": [{"role": "user", "parts": [{"text": "Create a layered vector banana badge"}]}],
		"generationConfig": {
			"responseModalities": ["TEXT", "IMAGE"],
			"imageConfig": {
				"aspectRatio": "16:9",
				"imageSize": "8K",
				"background": "TRANSPARENT",
				"task": "SVG_LAYERING"
			},
			"thinkingConfig": {
				"thinkingLevel": "high",
				"includeThoughts": true
			}
		}
	}`)

	assertImageGenEnvelope := func(t *testing.T, body []byte, wantImageSize string) {
		t.Helper()
		if got := ojson.GetBytesNoCopy(body, "requestType").String(); got != "image_gen" {
			t.Fatalf("requestType = %q, want image_gen; body=%s", got, body)
		}
		if got := ojson.GetBytesNoCopy(body, "requestId").String(); !strings.HasPrefix(got, "image_gen/") {
			t.Fatalf("requestId = %q, want image_gen/ prefix; body=%s", got, body)
		}
		if ojson.GetBytesNoCopy(body, "request.sessionId").Exists() {
			t.Fatalf("image_gen request must not synthesize request.sessionId; body=%s", body)
		}
		for _, forbiddenLabel := range []string{"cascade_id", "root_cascade_id", "trajectory_id", "model_enum", "used_claude"} {
			if ojson.GetBytesNoCopy(body, "request.labels."+forbiddenLabel).Exists() {
				t.Fatalf("image_gen request leaked agent label %q; body=%s", forbiddenLabel, body)
			}
		}
		if got := ojson.GetBytesNoCopy(body, "request.generationConfig.thinkingConfig.thinkingLevel").String(); !strings.EqualFold(got, "HIGH") {
			t.Fatalf("thinkingLevel = %q, want HIGH (must not be stripped); body=%s", got, body)
		}
		if !ojson.GetBytesNoCopy(body, "request.generationConfig.thinkingConfig.includeThoughts").Bool() {
			t.Fatalf("includeThoughts = false, want true; body=%s", body)
		}
		if got := ojson.GetBytesNoCopy(body, "request.generationConfig.imageConfig.aspectRatio").String(); got != "16:9" {
			t.Fatalf("aspectRatio = %q, want 16:9; body=%s", got, body)
		}
		if got := ojson.GetBytesNoCopy(body, "request.generationConfig.imageConfig.background").String(); got != "TRANSPARENT" {
			t.Fatalf("background = %q, want TRANSPARENT; body=%s", got, body)
		}
		if got := ojson.GetBytesNoCopy(body, "request.generationConfig.imageConfig.task").String(); got != "SVG_LAYERING" {
			t.Fatalf("task = %q, want SVG_LAYERING; body=%s", got, body)
		}
		if got := ojson.GetBytesNoCopy(body, "request.generationConfig.imageConfig.imageSize").String(); got != wantImageSize {
			t.Fatalf("imageSize = %q, want %s; body=%s", got, wantImageSize, body)
		}
	}

	t.Run("non-stream generateContent routes via executeClaudeNonStream and preserves image+signature", func(t *testing.T) {
		req := cliproxyexecutor.Request{
			Model:   modelID,
			Payload: geminiPayload,
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			ResponseFormat:  sdktranslator.FormatGemini,
			OriginalRequest: geminiPayload,
		}
		resp, errExec := exec.Execute(context.Background(), auth, req, opts)
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}

		mu.Lock()
		lastPath := capturedPaths[len(capturedPaths)-1]
		lastBody := capturedBodies[len(capturedBodies)-1]
		mu.Unlock()

		if lastPath != antigravityStreamPath {
			t.Fatalf("upstream path = %q, want %q via executeClaudeNonStream", lastPath, antigravityStreamPath)
		}
		assertImageGenEnvelope(t, lastBody, "4K")

		parts := ojson.GetBytesNoCopy(resp.Payload, "candidates.0.content.parts").Array()
		if len(parts) != 2 {
			t.Fatalf("len(parts) = %d, want 2; resp=%s", len(parts), resp.Payload)
		}
		if got := parts[1].Get("inlineData.data").String(); got != imageData {
			t.Fatalf("parts[1].inlineData.data = %q, want %q; resp=%s", got, imageData, resp.Payload)
		}
		if got := parts[1].Get("thoughtSignature").String(); got != thoughtSig {
			t.Fatalf("parts[1].thoughtSignature = %q, want %q; resp=%s", got, thoughtSig, resp.Payload)
		}
	})

	t.Run("stream streamGenerateContent preserves image_gen envelope and thinkingConfig", func(t *testing.T) {
		req := cliproxyexecutor.Request{
			Model:   modelID,
			Payload: geminiPayload,
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			ResponseFormat:  sdktranslator.FormatGemini,
			Stream:          true,
			OriginalRequest: geminiPayload,
		}
		streamRes, errExec := exec.ExecuteStream(context.Background(), auth, req, opts)
		if errExec != nil {
			t.Fatalf("ExecuteStream() error = %v", errExec)
		}

		var chunks [][]byte
		for chunk := range streamRes.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
			if len(chunk.Payload) > 0 {
				chunks = append(chunks, chunk.Payload)
			}
		}

		mu.Lock()
		lastPath := capturedPaths[len(capturedPaths)-1]
		lastBody := capturedBodies[len(capturedBodies)-1]
		mu.Unlock()

		if lastPath != antigravityStreamPath {
			t.Fatalf("upstream path = %q, want %q", lastPath, antigravityStreamPath)
		}
		assertImageGenEnvelope(t, lastBody, "4K")

		foundImage := false
		for _, c := range chunks {
			for _, part := range ojson.GetBytesNoCopy(c, "candidates.0.content.parts").Array() {
				if part.Get("inlineData.data").String() == imageData && part.Get("thoughtSignature").String() == thoughtSig {
					foundImage = true
				}
			}
		}
		if !foundImage {
			t.Fatalf("stream output missing inlineData+thoughtSignature; chunks=%q", chunks)
		}
	})

	t.Run("sparse live catalog entry without thinking still falls back to antigravity static thinking levels end-to-end", func(t *testing.T) {
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(auth.ID, "antigravity", []*registry.ModelInfo{
			{
				ID:   modelID,
				Type: "antigravity",
			},
		})
		t.Cleanup(func() { reg.UnregisterClient(auth.ID) })

		req := cliproxyexecutor.Request{
			Model:   modelID + "(high)",
			Payload: geminiPayload,
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			ResponseFormat:  sdktranslator.FormatGemini,
			OriginalRequest: geminiPayload,
		}
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute() with sparse live ModelInfo error = %v", errExec)
		}
		mu.Lock()
		lastPath := capturedPaths[len(capturedPaths)-1]
		lastBody := capturedBodies[len(capturedBodies)-1]
		mu.Unlock()
		if lastPath != antigravityStreamPath {
			t.Fatalf("upstream path = %q, want %q", lastPath, antigravityStreamPath)
		}
		assertImageGenEnvelope(t, lastBody, "4K")
	})

	t.Run("mixed-case Gemini-Nano-Banana-3 routes via executeClaudeNonStream with image_gen envelope and thinkingConfig", func(t *testing.T) {
		req := cliproxyexecutor.Request{
			Model:   "Gemini-Nano-Banana-3",
			Payload: geminiPayload,
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			ResponseFormat:  sdktranslator.FormatGemini,
			OriginalRequest: geminiPayload,
		}
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute(Gemini-Nano-Banana-3) error = %v", errExec)
		}
		mu.Lock()
		lastPath := capturedPaths[len(capturedPaths)-1]
		lastBody := capturedBodies[len(capturedBodies)-1]
		mu.Unlock()
		if lastPath != antigravityStreamPath {
			t.Fatalf("upstream path = %q, want %q via executeClaudeNonStream", lastPath, antigravityStreamPath)
		}
		assertImageGenEnvelope(t, lastBody, "8K")
	})
}

func TestAntigravityNanoBanana3_MultiCandidateNonStreamAndRequestTypes(t *testing.T) {
	const modelID = "gemini-nano-banana-3"

	t.Run("convertStreamChunksToNonStream preserves split-frame and trailing-frame multi-candidate images", func(t *testing.T) {
		exec := NewAntigravityExecutor(&config.Config{})

		// Case 1: Split frames by candidate.index with snake_case inline_data / thought_signature on candidate 1.
		splitOut := exec.convertStreamChunksToNonStream([][]byte{
			[]byte(`{"response":{"candidates":[{"index":0,"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"Q0FORDA="}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":10,"totalTokenCount":14},"modelVersion":"` + modelID + `","responseId":"resp_split"}}`),
			[]byte(`{"response":{"candidates":[{"index":1,"content":{"role":"model","parts":[{"inline_data":{"mimeType":"image/svg+xml","data":"Q0FORDE="},"thought_signature":"c2lnMQ=="}]},"finish_reason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":20,"totalTokenCount":24},"modelVersion":"` + modelID + `","responseId":"resp_split"}}`),
		})
		splitCands := ojson.GetBytesNoCopy(splitOut, "response.candidates").Array()
		if len(splitCands) != 2 {
			t.Fatalf("split len(candidates) = %d, want 2; out=%s", len(splitCands), splitOut)
		}
		if got := splitCands[0].Get("content.parts.0.inlineData.data").String(); got != "Q0FORDA=" {
			t.Fatalf("split cand0 data = %q, want Q0FORDA=; out=%s", got, splitOut)
		}
		if got := splitCands[1].Get("content.parts.0.inlineData.data").String(); got != "Q0FORDE=" {
			t.Fatalf("split cand1 normalized inlineData.data = %q, want Q0FORDE=; out=%s", got, splitOut)
		}
		if got := splitCands[1].Get("content.parts.0.thoughtSignature").String(); got != "c2lnMQ==" {
			t.Fatalf("split cand1 normalized thoughtSignature = %q, want c2lnMQ==; out=%s", got, splitOut)
		}
		if splitCands[1].Get("content.parts.0.inline_data").Exists() || splitCands[1].Get("content.parts.0.thought_signature").Exists() {
			t.Fatalf("split cand1 leaked snake_case part fields; out=%s", splitOut)
		}

		// Case 2: Multi-candidate frame [cand0, cand1] followed by a 1-candidate terminal frame.
		trailingOut := exec.convertStreamChunksToNonStream([][]byte{
			[]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"SU1HMA=="}}]}},{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"SU1HMQ=="}}]},"finishReason":"STOP"}],"modelVersion":"` + modelID + `"}}`),
			[]byte(`{"response":{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":30,"totalTokenCount":35}}}`),
		})
		trailingCands := ojson.GetBytesNoCopy(trailingOut, "response.candidates").Array()
		if len(trailingCands) != 2 {
			t.Fatalf("trailing len(candidates) = %d, want 2 (cand1 must not be dropped); out=%s", len(trailingCands), trailingOut)
		}
		if got := trailingCands[0].Get("content.parts.0.inlineData.data").String(); got != "SU1HMA==" {
			t.Fatalf("trailing cand0 data = %q, want SU1HMA==; out=%s", got, trailingOut)
		}
		if got := trailingCands[0].Get("finishReason").String(); got != "STOP" {
			t.Fatalf("trailing cand0 finishReason = %q, want STOP; out=%s", got, trailingOut)
		}
		if got := trailingCands[1].Get("content.parts.0.inlineData.data").String(); got != "SU1HMQ==" {
			t.Fatalf("trailing cand1 data = %q, want SU1HMQ==; out=%s", got, trailingOut)
		}
	})

	t.Run("web_search and explicit non-image_gen requestType on image model do not stamp image_gen requestId", func(t *testing.T) {
		wsDoc := ojson.NewDocString(`{"requestType":"web_search","request":{"contents":[{"role":"user","parts":[{"text":"latest news"}]}]}}`)
		isAgent := geminiToAntigravityDocForAuthWithFailover(wsDoc, cliproxyauth.AntigravityModelSelection{ID: modelID}, "project-nb3", nil, false, false, false)
		if isAgent {
			t.Fatalf("web_search on %s returned isAgent=true, want false", modelID)
		}
		if got := wsDoc.Get("requestType").String(); got != "web_search" {
			t.Fatalf("requestType = %q, want web_search; doc=%s", got, wsDoc.String())
		}
		if got := wsDoc.Get("requestId").String(); strings.HasPrefix(got, "image_gen/") {
			t.Fatalf("web_search stamped image_gen requestId %q; doc=%s", got, wsDoc.String())
		}

		wsFailoverDoc := ojson.NewDocString(`{"requestType":"web_search","requestId":"web_search/old-id","request":{"labels":{"request_id":"old-label"},"contents":[{"role":"user","parts":[{"text":"latest news"}]}]}}`)
		geminiToAntigravityDocForAuthWithFailover(wsFailoverDoc, cliproxyauth.AntigravityModelSelection{ID: modelID}, "project-nb3", nil, false, true, false)
		if got := wsFailoverDoc.Get("requestId").String(); !strings.HasPrefix(got, "web_search/") || got == "web_search/old-id" {
			t.Fatalf("web_search failover requestId = %q, want rotated web_search/...; doc=%s", got, wsFailoverDoc.String())
		}
		if got := wsFailoverDoc.Get("request.labels.request_id").String(); !strings.HasPrefix(got, "web_search/") {
			t.Fatalf("web_search failover request.labels.request_id = %q, want web_search/...; doc=%s", got, wsFailoverDoc.String())
		}

		explicitAgentDoc := ojson.NewDocString(`{"requestType":"agent","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		if isAgentExplicit := geminiToAntigravityDocForAuthWithFailover(explicitAgentDoc, cliproxyauth.AntigravityModelSelection{ID: modelID}, "project-nb3", nil, false, false, false); isAgentExplicit {
			t.Fatalf("explicit agent requestType on image model returned isAgent=true, want false")
		}
		if got := explicitAgentDoc.Get("requestId").String(); strings.HasPrefix(got, "image_gen/") {
			t.Fatalf("explicit agent requestType stamped image_gen requestId %q; doc=%s", got, explicitAgentDoc.String())
		}
		if explicitAgentDoc.Get("request.sessionId").Exists() {
			t.Fatalf("image model unexpectedly synthesized sessionId; doc=%s", explicitAgentDoc.String())
		}
	})

	t.Run("deprecated reroute to gemini-nano-banana-3 uses executeClaudeNonStream with single catalog read", func(t *testing.T) {
		client := &antigravityThinkingGroupsKV{fakeAntigravityKVClient: newFakeAntigravityKVClient()}
		useFakeAntigravityKVClient(t, client.fakeAntigravityKVClient, true, nil)
		kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return client, true, nil })

		var (
			mu           sync.Mutex
			capturedPath string
			capturedBody []byte
		)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			capturedPath = r.URL.Path
			capturedBody = raw
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"UkVST1VURQ=="}}]},"finishReason":"STOP"}],"modelVersion":"`+modelID+`"}}`+"\n\n")
		}))
		defer upstream.Close()

		scope := strings.Repeat("c", 64)
		auth := &cliproxyauth.Auth{
			ID:       "antigravity-nb3-reroute-auth",
			Provider: "antigravity",
			Status:   cliproxyauth.StatusActive,
			Metadata: map[string]any{
				"access_token":  "token-nb3-reroute",
				"refresh_token": "refresh-nb3-reroute",
				"project_id":    "project-nb3-reroute",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
			Attributes: map[string]string{
				"base_url": upstream.URL,
				cliproxyauth.AntigravityModelEnumHomeScopeAttribute: scope,
			},
		}
		key := "antigravity:model-enums:v1:" + kvstore.HashKeyPart(auth.ID) + ":" + scope
		client.values[key] = []byte(`{"scope":"` + scope + `","models":{"` + modelID + `":"MODEL_PLACEHOLDER_M900"},"deprecatedReroutes":{"legacy-banana":"` + modelID + `"}}`)

		exec := NewAntigravityExecutor(&config.Config{})
		payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"draw a banana"}]}]}`)
		prevReads := client.catalogReads
		resp, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "legacy-banana",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			ResponseFormat:  sdktranslator.FormatGemini,
			OriginalRequest: payload,
		})
		if errExec != nil {
			t.Fatalf("Execute(rerouted legacy-banana) error = %v", errExec)
		}
		if reads := client.catalogReads - prevReads; reads != 1 {
			t.Fatalf("catalog reads = %d, want 1", reads)
		}
		mu.Lock()
		gotPath, gotBody := capturedPath, capturedBody
		mu.Unlock()
		if gotPath != antigravityStreamPath {
			t.Fatalf("rerouted upstream path = %q, want %q", gotPath, antigravityStreamPath)
		}
		if got := ojson.GetBytesNoCopy(gotBody, "model").String(); got != modelID {
			t.Fatalf("rerouted upstream model = %q, want %q; body=%s", got, modelID, gotBody)
		}
		if got := ojson.GetBytesNoCopy(gotBody, "requestType").String(); got != "image_gen" {
			t.Fatalf("rerouted requestType = %q, want image_gen; body=%s", got, gotBody)
		}
		if got := ojson.GetBytesNoCopy(resp.Payload, "candidates.0.content.parts.0.inlineData.data").String(); got != "UkVST1VURQ==" {
			t.Fatalf("rerouted response image = %q, want UkVST1VURQ==; resp=%s", got, resp.Payload)
		}
	})
}

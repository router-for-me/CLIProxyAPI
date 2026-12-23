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
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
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

	assertImageGenEnvelope := func(t *testing.T, body []byte) {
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
		// Verify Payload.Override ran as the final semantic barrier.
		if got := ojson.GetBytesNoCopy(body, "request.generationConfig.imageConfig.imageSize").String(); got != "4K" {
			t.Fatalf("imageSize = %q, want 4K from Payload.Override barrier; body=%s", got, body)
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
		assertImageGenEnvelope(t, lastBody)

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
		assertImageGenEnvelope(t, lastBody)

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

	t.Run("live catalog entry without thinking still falls back to antigravity static thinking levels", func(t *testing.T) {
		// Ensure static [antigravity] catalog provides thinking levels even when
		// no client-scoped ModelInfo is registered yet.
		info := registry.LookupStaticModelInfoByChannel(modelID, "antigravity")
		if info == nil || info.Thinking == nil || len(info.Thinking.Levels) == 0 {
			t.Fatalf("LookupStaticModelInfoByChannel(%q, antigravity) = %+v, want Thinking.Levels", modelID, info)
		}
		if !helps.IsGeminiGenerateContentImageModelForProvider("antigravity", modelID) {
			t.Fatalf("IsGeminiGenerateContentImageModelForProvider(antigravity, %q) = false, want true", modelID)
		}
	})
}

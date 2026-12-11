package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestVertexNanoBanana3ForcesGlobalLocationForServiceAccount(t *testing.T) {
	var seenHosts []string
	var seenPaths []string
	var seenBodies [][]byte

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"vertex-token","token_type":"Bearer","expires_in":3600}`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		seenHosts = append(seenHosts, r.Host)
		seenPaths = append(seenPaths, r.URL.Path)
		seenBodies = append(seenBodies, raw)
		if strings.Contains(r.URL.Path, ":countTokens") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"totalTokens":42}`)
			return
		}
		if strings.Contains(r.URL.Path, ":streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"UE5H"}},{"inlineData":{"mimeType":"image/svg+xml","data":"U1ZH"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":20,"totalTokenCount":30}}`+"\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"UE5H"}},{"inlineData":{"mimeType":"image/svg+xml","data":"U1ZH"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":20,"totalTokenCount":30}}`)
	}))
	defer server.Close()

	var serviceAccount map[string]any
	if errUnmarshal := json.Unmarshal(testVertexServiceAccountJSON(t, server.URL+"/token"), &serviceAccount); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "vertex",
		Metadata: map[string]any{
			"project_id":      "proxy-test",
			"location":        "us-central1",
			"service_account": serviceAccount,
		},
	}

	target, errParse := parseTestURL(t, server.URL)
	if errParse != nil {
		t.Fatal(errParse)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	t.Cleanup(transport.CloseIdleConnections)

	var capturedOriginalHosts []string
	redirectRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/token" {
			capturedOriginalHosts = append(capturedOriginalHosts, req.URL.Host)
		}
		return issue6258RedirectTransport{target: target, base: transport}.RoundTrip(req)
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", redirectRT)

	cfg := &config.Config{}
	cfg.Payload.Override = []config.PayloadRule{
		{
			Models: []config.PayloadModelRule{{Name: "gemini-nano-banana-3", Protocol: "gemini"}},
			Params: map[string]any{"generationConfig.imageConfig.imageSize": "4K"},
		},
	}
	exec := NewGeminiVertexExecutor(cfg)

	req := cliproxyexecutor.Request{
		Model: "gemini-nano-banana-3",
		Payload: []byte(`{
			"contents":[{"role":"user","parts":[{"text":"layered icon"}]}],
			"generationConfig":{
				"responseModalities":["IMAGE"],
				"imageConfig":{
					"imageSize":"2K",
					"background":"TRANSPARENT",
					"task":"SVG_LAYERING"
				}
			}
		}`),
	}
	opts := cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatGemini,
		ResponseFormat: sdktranslator.FormatGemini,
	}

	if _, errExec := exec.Execute(ctx, auth, req, opts); errExec != nil {
		t.Fatalf("Execute() error = %v", errExec)
	}

	streamRes, errStream := exec.ExecuteStream(ctx, auth, req, opts)
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}
	var streamBuf bytes.Buffer
	for chunk := range streamRes.Chunks {
		if chunk.Err != nil {
			t.Fatalf("ExecuteStream() chunk error = %v", chunk.Err)
		}
		streamBuf.Write(chunk.Payload)
	}
	if !strings.Contains(streamBuf.String(), "image/svg+xml") {
		t.Fatalf("stream response lost image/svg+xml: %s", streamBuf.String())
	}

	if _, errCount := exec.CountTokens(ctx, auth, req, opts); errCount != nil {
		t.Fatalf("CountTokens() error = %v", errCount)
	}

	wantPaths := []string{
		"/v1/projects/proxy-test/locations/global/publishers/google/models/gemini-nano-banana-3:generateContent",
		"/v1/projects/proxy-test/locations/global/publishers/google/models/gemini-nano-banana-3:streamGenerateContent",
		"/v1/projects/proxy-test/locations/global/publishers/google/models/gemini-nano-banana-3:countTokens",
	}
	if len(seenPaths) != len(wantPaths) {
		t.Fatalf("seenPaths = %v, want %v", seenPaths, wantPaths)
	}
	for i, wantPath := range wantPaths {
		if seenPaths[i] != wantPath {
			t.Fatalf("path[%d] = %q, want %q", i, seenPaths[i], wantPath)
		}
		if capturedOriginalHosts[i] != "aiplatform.googleapis.com" {
			t.Fatalf("host[%d] = %q, want aiplatform.googleapis.com", i, capturedOriginalHosts[i])
		}
	}

	// Verify Nano Banana 3 fields pass through and payload override acts as the final semantic barrier.
	if got := ojson.GetBytesNoCopy(seenBodies[0], "generationConfig.imageConfig.task").String(); got != "SVG_LAYERING" {
		t.Fatalf("imageConfig.task = %q, want SVG_LAYERING; body=%s", got, seenBodies[0])
	}
	if got := ojson.GetBytesNoCopy(seenBodies[0], "generationConfig.imageConfig.background").String(); got != "TRANSPARENT" {
		t.Fatalf("imageConfig.background = %q, want TRANSPARENT; body=%s", got, seenBodies[0])
	}
	if got := ojson.GetBytesNoCopy(seenBodies[0], "generationConfig.imageConfig.imageSize").String(); got != "4K" {
		t.Fatalf("payload override imageSize = %q, want 4K; body=%s", got, seenBodies[0])
	}
}

func TestVertexAPIKeyModelsURLNanoBanana3GlobalLocation(t *testing.T) {
	cases := []struct {
		name    string
		baseURL string
		model   string
		action  string
		want    string
	}{
		{
			name:    "regional google vertex host and location rewritten to global",
			baseURL: "https://us-central1-aiplatform.googleapis.com/v1/projects/p1/locations/us-central1/publishers/google/models",
			model:   "gemini-nano-banana-3",
			action:  "generateContent",
			want:    "https://aiplatform.googleapis.com/v1/projects/p1/locations/global/publishers/google/models/gemini-nano-banana-3:generateContent",
		},
		{
			name:    "regional short google vertex host rewritten to global",
			baseURL: "https://us-central1-aiplatform.googleapis.com",
			model:   "gemini-nano-banana-3",
			action:  "streamGenerateContent",
			want:    "https://aiplatform.googleapis.com/v1/publishers/google/models/gemini-nano-banana-3:streamGenerateContent",
		},
		{
			name:    "third-party relay keeps host while rewriting vertex projects/locations segment to global",
			baseURL: "https://relay.example.com/v1/projects/p1/locations/us-central1/publishers/google/models",
			model:   "gemini-nano-banana-3",
			action:  "generateContent",
			want:    "https://relay.example.com/v1/projects/p1/locations/global/publishers/google/models/gemini-nano-banana-3:generateContent",
		},
		{
			name:    "custom relay with non-vertex locations route prefix is preserved untouched",
			baseURL: "https://relay.example/locations/team-a/v1",
			model:   "gemini-nano-banana-3",
			action:  "generateContent",
			want:    "https://relay.example/locations/team-a/v1/publishers/google/models/gemini-nano-banana-3:generateContent",
		},
		{
			name:    "custom relay preserves percent-encoded path prefix while rewriting projects/locations",
			baseURL: "https://relay.example/proxy/tenant%2Fblue/v1/projects/p1/locations/us-central1/publishers/google/models",
			model:   "gemini-nano-banana-3",
			action:  "generateContent",
			want:    "https://relay.example/proxy/tenant%2Fblue/v1/projects/p1/locations/global/publishers/google/models/gemini-nano-banana-3:generateContent",
		},
		{
			name:    "other models preserve configured regional endpoint",
			baseURL: "https://us-central1-aiplatform.googleapis.com/v1/projects/p1/locations/us-central1/publishers/google/models",
			model:   "gemini-4-argon",
			action:  "generateContent",
			want:    "https://us-central1-aiplatform.googleapis.com/v1/projects/p1/locations/us-central1/publishers/google/models/gemini-4-argon:generateContent",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := vertexAPIKeyModelsURL(tc.baseURL, tc.model, tc.action); got != tc.want {
				t.Fatalf("vertexAPIKeyModelsURL(%q, %q, %q) = %q, want %q", tc.baseURL, tc.model, tc.action, got, tc.want)
			}
		})
	}
}

func TestGeminiExecutorResponsesImageGenerationRespectsDisableImageGeneration(t *testing.T) {
	var (
		mu         sync.Mutex
		seenBodies [][]byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		seenBodies = append(seenBodies, raw)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"modelVersion":"gemini-nano-banana-3"}`)
	}))
	defer srv.Close()

	responsesPayload := []byte(`{
		"model": "gemini-nano-banana-3",
		"input": [{"type":"message","role":"user","content":[{"type":"input_text","text":"Draw a badge"},{"type":"input_image","image_url":"data:image/png;base64,SU1BR0Ux"}]}],
		"tools": [{"type":"image_generation","size":"1920x1080","background":"transparent","input_image_mask":{"image_url":"data:image/png;base64,TUFTSw=="}}],
		"tool_choice": {"type":"image_generation"}
	}`)
	auth := &cliproxyauth.Auth{
		ID:       "gemini-disable-img-test",
		Provider: "gemini",
		Attributes: map[string]string{
			"api_key":  "test-key",
			"base_url": srv.URL,
		},
	}

	t.Run("chat mode strips image_generation on /v1/responses", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.DisableImageGeneration = config.DisableImageGenerationChat
		exec := NewGeminiExecutor(cfg)
		req := cliproxyexecutor.Request{Model: "gemini-nano-banana-3", Payload: responsesPayload}
		opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAIResponse,
			ResponseFormat: sdktranslator.FormatOpenAIResponse,
			Metadata:       map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/responses"},
		}
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		mu.Lock()
		body := seenBodies[len(seenBodies)-1]
		mu.Unlock()
		if ojson.GetBytesNoCopy(body, "generationConfig.imageConfig").Exists() {
			t.Fatalf("expected generationConfig.imageConfig stripped on /v1/responses, body=%s", body)
		}
		if ojson.GetBytesNoCopy(body, "generationConfig.responseModalities").Exists() {
			t.Fatalf("expected generationConfig.responseModalities stripped on /v1/responses, body=%s", body)
		}
		if parts := ojson.GetBytesNoCopy(body, "contents.0.parts").Array(); len(parts) != 2 {
			t.Fatalf("expected mask stripped (2 parts: text+image), got %d; body=%s", len(parts), body)
		}
	})

	t.Run("chat mode keeps image_generation on /v1/images/generations", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.DisableImageGeneration = config.DisableImageGenerationChat
		exec := NewGeminiExecutor(cfg)
		req := cliproxyexecutor.Request{Model: "gemini-nano-banana-3", Payload: responsesPayload}
		opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAIResponse,
			ResponseFormat: sdktranslator.FormatOpenAIResponse,
			Metadata:       map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/images/generations"},
		}
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		mu.Lock()
		body := seenBodies[len(seenBodies)-1]
		mu.Unlock()
		if got := ojson.GetBytesNoCopy(body, "generationConfig.imageConfig.imageSize").String(); got != "1920x1080" {
			t.Fatalf("expected imageSize=1920x1080 on /v1/images/generations, got %q; body=%s", got, body)
		}
	})

	t.Run("all mode strips image_generation while payload.override still runs last", func(t *testing.T) {
		cfg := &config.Config{}
		cfg.DisableImageGeneration = config.DisableImageGenerationAll
		cfg.Payload.Override = []config.PayloadRule{
			{
				Models: []config.PayloadModelRule{{Name: "gemini-nano-banana-3", Protocol: "gemini"}},
				Params: map[string]any{"generationConfig.imageConfig.imageSize": "2K"},
			},
		}
		exec := NewGeminiExecutor(cfg)
		req := cliproxyexecutor.Request{Model: "gemini-nano-banana-3", Payload: responsesPayload}
		opts := cliproxyexecutor.Options{
			SourceFormat:   sdktranslator.FormatOpenAIResponse,
			ResponseFormat: sdktranslator.FormatOpenAIResponse,
			Metadata:       map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/responses"},
		}
		if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		mu.Lock()
		body := seenBodies[len(seenBodies)-1]
		mu.Unlock()
		if ojson.GetBytesNoCopy(body, "generationConfig.imageConfig.background").Exists() {
			t.Fatalf("expected client tool background stripped under DisableImageGenerationAll, body=%s", body)
		}
		if got := ojson.GetBytesNoCopy(body, "generationConfig.imageConfig.imageSize").String(); got != "2K" {
			t.Fatalf("expected payload.override imageSize=2K, got %q; body=%s", got, body)
		}
	})

	t.Run("non-canonical image_generation tool name cannot bypass disable-image-generation", func(t *testing.T) {
		nonCanonicalPayload := []byte(`{
			"model": "gemini-nano-banana-3",
			"input": [{"type":"message","role":"user","content":[{"type":"input_text","text":"Edit"},{"type":"input_image","image_url":"data:image/png;base64,QkFTRQ=="}]}],
			"tools": [{"type":" IMAGE_GENERATION ","size":"1920x1080","input_image_mask":{"image_url":"data:image/png;base64,TUFTSw=="}}],
			"tool_choice": {"type":" IMAGE_GENERATION "}
		}`)
		for _, mode := range []config.DisableImageGenerationMode{config.DisableImageGenerationChat, config.DisableImageGenerationAll} {
			cfg := &config.Config{}
			cfg.DisableImageGeneration = mode
			exec := NewGeminiExecutor(cfg)
			req := cliproxyexecutor.Request{Model: "gemini-nano-banana-3", Payload: nonCanonicalPayload}
			opts := cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatOpenAIResponse,
				ResponseFormat: sdktranslator.FormatOpenAIResponse,
				Metadata:       map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/responses"},
			}
			if _, errExec := exec.Execute(context.Background(), auth, req, opts); errExec != nil {
				t.Fatalf("mode=%v Execute() error = %v", mode, errExec)
			}
			mu.Lock()
			body := seenBodies[len(seenBodies)-1]
			mu.Unlock()
			if ojson.GetBytesNoCopy(body, "generationConfig.imageConfig").Exists() {
				t.Fatalf("mode=%v expected non-canonical tool imageConfig stripped, body=%s", mode, body)
			}
			if ojson.GetBytesNoCopy(body, "generationConfig.responseModalities").Exists() {
				t.Fatalf("mode=%v expected non-canonical tool responseModalities stripped, body=%s", mode, body)
			}
		}
	})
}

package openai

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/ojson"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestImagesModelValidationAllowsGeminiImageModels(t *testing.T) {
	if !isSupportedImagesModel("gemini-nano-banana-3") {
		t.Fatal("expected gemini-nano-banana-3 to be supported on /v1/images/*")
	}
	if !isSupportedImagesModel("Gemini-Nano-Banana-3") {
		t.Fatal("expected mixed-case Gemini-Nano-Banana-3 to be supported on /v1/images/*")
	}
	if !isSupportedImagesModel("gemini-nano-banana-3(high)") {
		t.Fatal("expected gemini-nano-banana-3(high) to be supported on /v1/images/*")
	}
	if !isSupportedImagesModel("antigravity/gemini-nano-banana-3") {
		t.Fatal("expected antigravity/gemini-nano-banana-3 to be supported on /v1/images/*")
	}
	if !isSupportedImagesModel("gemini-3.1-flash-image") {
		t.Fatal("expected gemini-3.1-flash-image to be supported on /v1/images/*")
	}
	if isSupportedImagesModel("gemini-2.5-pro") {
		t.Fatal("expected text-only gemini-2.5-pro to be rejected on /v1/images/*")
	}
}

func TestGeminiImagesGenerationsAndEditsNanoBanana3(t *testing.T) {
	var (
		mu             sync.Mutex
		capturedPaths  []string
		capturedBodies [][]byte
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedPaths = append(capturedPaths, r.URL.Path)
		capturedBodies = append(capturedBodies, raw)
		mu.Unlock()

		respJSON := `{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"RFJBRlQ="}},{"inlineData":{"mimeType":"image/png","data":"UE5HX1BSRVZJRVc="}},{"inlineData":{"mimeType":"image/svg+xml","data":"PHN2Zz48L3N2Zz4="}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":40,"totalTokenCount":52},"modelVersion":"gemini-nano-banana-3","responseId":"resp_img_nb3"}`
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+respJSON+"\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, respJSON)
	}))
	defer upstream.Close()

	cfg := &internalconfig.Config{
		SDKConfig: sdkconfig.SDKConfig{},
	}
	cfg.Payload.Default = []internalconfig.PayloadRule{
		{
			Models: []internalconfig.PayloadModelRule{{Name: "gemini-nano-banana-3", Protocol: "gemini"}},
			Params: map[string]any{"generationConfig.imageConfig.imageSize": "2K"},
		},
	}

	exec := runtimeexecutor.NewGeminiExecutor(cfg)
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.RegisterExecutor(exec)
	auth := &coreauth.Auth{
		ID:       "gemini-nb3-test-auth",
		Provider: "gemini",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"api_key":  "test-gemini-key",
			"base_url": upstream.URL,
		},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register: %v", errRegister)
	}

	modelRegistry := registry.GetGlobalRegistry()
	modelRegistry.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{
		{
			ID:                        "gemini-nano-banana-3",
			Object:                    "model",
			OwnedBy:                   "google",
			Type:                      "gemini",
			Name:                      "models/gemini-nano-banana-3",
			SupportedInputModalities:  []string{"text", "image", "video"},
			SupportedOutputModalities: []string{"text", "image"},
			Thinking:                  &registry.ThinkingSupport{Levels: []string{"minimal", "medium", "high"}},
		},
	})
	manager.RefreshSchedulerEntry(auth.ID)
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(auth.ID)
	})

	base := handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)
	handler := NewOpenAIAPIHandler(base)

	t.Run("generations non-stream SVG_LAYERING and payload default", func(t *testing.T) {
		body := strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"Minimalist vector badge","background":"transparent","task":"SVG_LAYERING","output_format":"png","response_format":"url"}`)
		resp := performImagesEndpointRequest(t, imagesGenerationsPath, "application/json", body, handler.ImagesGenerations)
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", resp.Code, resp.Body.String())
		}
		data := ojson.GetBytesNoCopy(resp.Body.Bytes(), "data").Array()
		if len(data) != 2 {
			t.Fatalf("len(data) = %d, want 2 (png + svg); body=%s", len(data), resp.Body.String())
		}
		if got := data[0].Get("url").String(); got != "data:image/png;base64,UE5HX1BSRVZJRVc=" {
			t.Fatalf("data[0].url = %q", got)
		}
		if got := data[1].Get("url").String(); got != "data:image/svg+xml;base64,PHN2Zz48L3N2Zz4=" {
			t.Fatalf("data[1].url = %q", got)
		}
		if ojson.GetBytesNoCopy(resp.Body.Bytes(), "output_format").Exists() {
			t.Fatalf("mixed PNG+SVG response must omit single top-level output_format; body=%s", resp.Body.String())
		}
		if data[0].Get("output_format").String() != "png" || data[0].Get("mime_type").String() != "image/png" {
			t.Fatalf("data[0] format/mime = %s, want png / image/png", data[0].Raw)
		}
		if data[1].Get("output_format").String() != "svg" || data[1].Get("mime_type").String() != "image/svg+xml" {
			t.Fatalf("data[1] format/mime = %s, want svg / image/svg+xml", data[1].Raw)
		}
		if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "usage.input_tokens").Int(); got != 12 {
			t.Fatalf("usage.input_tokens = %d, want 12; body=%s", got, resp.Body.String())
		}
		if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "usage.output_tokens").Int(); got != 40 {
			t.Fatalf("usage.output_tokens = %d, want 40; body=%s", got, resp.Body.String())
		}
		if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "usage.total_tokens").Int(); got != 52 {
			t.Fatalf("usage.total_tokens = %d, want 52; body=%s", got, resp.Body.String())
		}

		mu.Lock()
		lastBody := capturedBodies[len(capturedBodies)-1]
		mu.Unlock()
		if got := ojson.GetBytesNoCopy(lastBody, "generationConfig.imageConfig.background").String(); got != "TRANSPARENT" {
			t.Fatalf("upstream background = %q, want TRANSPARENT; body=%s", got, lastBody)
		}
		if got := ojson.GetBytesNoCopy(lastBody, "generationConfig.imageConfig.task").String(); got != "SVG_LAYERING" {
			t.Fatalf("upstream task = %q, want SVG_LAYERING; body=%s", got, lastBody)
		}
		if got := ojson.GetBytesNoCopy(lastBody, "generationConfig.imageConfig.imageSize").String(); got != "2K" {
			t.Fatalf("payload.default imageSize = %q, want 2K; body=%s", got, lastBody)
		}
	})

	t.Run("generations stream returns both png and svg events", func(t *testing.T) {
		body := strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"Vector badge","size":"1920x1080","stream":true,"response_format":"url"}`)
		resp := performImagesEndpointRequest(t, imagesGenerationsPath, "application/json", body, handler.ImagesGenerations)
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", resp.Code, resp.Body.String())
		}
		text := resp.Body.String()
		if !strings.Contains(text, "data:image/png;base64,UE5HX1BSRVZJRVc=") || !strings.Contains(text, "data:image/svg+xml;base64,PHN2Zz48L3N2Zz4=") {
			t.Fatalf("stream SSE missing expected image outputs: %s", text)
		}
		if !strings.Contains(text, `"output_format":"png","mime_type":"image/png"`) || !strings.Contains(text, `"output_format":"svg","mime_type":"image/svg+xml"`) {
			t.Fatalf("stream SSE missing per-event output_format/mime_type: %s", text)
		}
		if !strings.Contains(text, `"total_tokens":52`) {
			t.Fatalf("stream SSE missing usage total_tokens=52: %s", text)
		}
		mu.Lock()
		lastBody := capturedBodies[len(capturedBodies)-1]
		mu.Unlock()
		if got := ojson.GetBytesNoCopy(lastBody, "generationConfig.imageConfig.imageSize").String(); got != "1920x1080" {
			t.Fatalf("upstream custom imageSize = %q, want 1920x1080; body=%s", got, lastBody)
		}
	})

	t.Run("edits multipart forwards image and binary mask roles and image_output_options", func(t *testing.T) {
		var buf bytes.Buffer
		writer := multipart.NewWriter(&buf)
		_ = writer.WriteField("model", "gemini-nano-banana-3")
		_ = writer.WriteField("prompt", "Replace the background cleanly")
		_ = writer.WriteField("image_size", "2K")
		_ = writer.WriteField("image_output_options", `{"mime_type":"image/webp","compression_quality":85}`)
		imgPart, _ := writer.CreateFormFile("image", "input.png")
		_, _ = imgPart.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
		maskPart, _ := writer.CreateFormFile("mask", "mask.png")
		_, _ = maskPart.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
		if errClose := writer.Close(); errClose != nil {
			t.Fatalf("writer.Close: %v", errClose)
		}

		resp := performImagesEndpointRequest(t, imagesEditsPath, writer.FormDataContentType(), &buf, handler.ImagesEdits)
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", resp.Code, resp.Body.String())
		}
		data := ojson.GetBytesNoCopy(resp.Body.Bytes(), "data").Array()
		if len(data) != 2 || data[0].Get("b64_json").String() != "UE5HX1BSRVZJRVc=" || data[1].Get("b64_json").String() != "PHN2Zz48L3N2Zz4=" {
			t.Fatalf("edits response data = %s", resp.Body.String())
		}
		if ojson.GetBytesNoCopy(resp.Body.Bytes(), "output_format").Exists() {
			t.Fatalf("default b64_json mixed PNG+SVG response must not claim single top-level output_format: %s", resp.Body.String())
		}
		if data[0].Get("output_format").String() != "png" || data[1].Get("output_format").String() != "svg" {
			t.Fatalf("per-item formats = [%q, %q], want [png, svg]; body=%s", data[0].Get("output_format").String(), data[1].Get("output_format").String(), resp.Body.String())
		}
		mu.Lock()
		lastBody := capturedBodies[len(capturedBodies)-1]
		mu.Unlock()
		if got := ojson.GetBytesNoCopy(lastBody, "generationConfig.imageConfig.imageSize").String(); got != "2K" {
			t.Fatalf("upstream imageSize = %q, want 2K; body=%s", got, lastBody)
		}
		if got := ojson.GetBytesNoCopy(lastBody, "generationConfig.imageConfig.imageOutputOptions.mimeType").String(); got != "image/webp" {
			t.Fatalf("upstream mimeType = %q, want image/webp; body=%s", got, lastBody)
		}
		if got := ojson.GetBytesNoCopy(lastBody, "generationConfig.imageConfig.imageOutputOptions.compressionQuality").Int(); got != 85 {
			t.Fatalf("upstream compressionQuality = %d, want 85; body=%s", got, lastBody)
		}
		parts := ojson.GetBytesNoCopy(lastBody, "contents.0.parts").Array()
		if len(parts) != 3 {
			t.Fatalf("expected 3 parts (text + base image + mask), got %d; body=%s", len(parts), lastBody)
		}
		if got := parts[1].Get("imageMetadata.referenceType").String(); got != "BASE_IMAGE" {
			t.Fatalf("base image referenceType = %q, want BASE_IMAGE; body=%s", got, lastBody)
		}
		if got := parts[2].Get("imageMetadata.referenceType").String(); got != "MASK" {
			t.Fatalf("mask referenceType = %q, want MASK; body=%s", got, lastBody)
		}
	})

	t.Run("edits multipart invalid or blank JSON object field returns 400", func(t *testing.T) {
		for _, badVal := range []string{"{not-json", "   ", "[]"} {
			var buf bytes.Buffer
			writer := multipart.NewWriter(&buf)
			_ = writer.WriteField("model", "gemini-nano-banana-3")
			_ = writer.WriteField("prompt", "Edit")
			_ = writer.WriteField("image_output_options", badVal)
			imgPart, _ := writer.CreateFormFile("image", "input.png")
			_, _ = imgPart.Write([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a})
			_ = writer.Close()

			resp := performImagesEndpointRequest(t, imagesEditsPath, writer.FormDataContentType(), &buf, handler.ImagesEdits)
			if resp.Code != http.StatusBadRequest {
				t.Fatalf("badVal=%q status = %d, want 400: %s", badVal, resp.Code, resp.Body.String())
			}
		}
	})

	t.Run("edits json remote mask and 8K upscale without mask", func(t *testing.T) {
		remoteMaskBody := strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"Edit sky","images":[{"image_url":"https://example.com/base.png"}],"mask":{"image_url":"https://example.com/mask.png"},"image_size":"2K"}`)
		resp := performImagesEndpointRequest(t, imagesEditsPath, "application/json", remoteMaskBody, handler.ImagesEdits)
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", resp.Code, resp.Body.String())
		}
		mu.Lock()
		lastBody := capturedBodies[len(capturedBodies)-1]
		mu.Unlock()
		parts := ojson.GetBytesNoCopy(lastBody, "contents.0.parts").Array()
		if len(parts) != 3 {
			t.Fatalf("expected 3 parts, got %d; body=%s", len(parts), lastBody)
		}
		if got := parts[1].Get("imageMetadata.referenceType").String(); got != "BASE_IMAGE" {
			t.Fatalf("parts[1].referenceType = %q, want BASE_IMAGE; body=%s", got, lastBody)
		}
		maskURI := parts[2].Get("fileData.fileUri").String()
		if maskURI == "" {
			maskURI = parts[2].Get("file_data.file_uri").String()
		}
		if maskURI != "https://example.com/mask.png" || parts[2].Get("imageMetadata.referenceType").String() != "MASK" {
			t.Fatalf("parts[2] = %s, want remote mask fileUri with MASK metadata", parts[2].Raw)
		}

		for _, badMask := range []string{`{}`, `{"image_url":{}}`, `{"image_url":{"url":123}}`} {
			invalidMaskBody := strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"Edit sky","images":[{"image_url":"https://example.com/base.png"}],"mask":` + badMask + `}`)
			badResp := performImagesEndpointRequest(t, imagesEditsPath, "application/json", invalidMaskBody, handler.ImagesEdits)
			if badResp.Code != http.StatusBadRequest {
				t.Fatalf("badMask=%s status = %d, want 400: %s", badMask, badResp.Code, badResp.Body.String())
			}
		}

		upscaleBody := strings.NewReader(`{"model":"gemini-nano-banana-3","prompt":"Upscale cleanly","images":[{"image_url":"https://example.com/base.png"}],"image_size":"8K","task":"UPSCALE"}`)
		upResp := performImagesEndpointRequest(t, imagesEditsPath, "application/json", upscaleBody, handler.ImagesEdits)
		if upResp.Code != http.StatusOK {
			t.Fatalf("8K upscale status = %d, want 200: %s", upResp.Code, upResp.Body.String())
		}
		mu.Lock()
		upCaptured := capturedBodies[len(capturedBodies)-1]
		mu.Unlock()
		if got := ojson.GetBytesNoCopy(upCaptured, "generationConfig.imageConfig.imageSize").String(); got != "8K" {
			t.Fatalf("upscale imageSize = %q, want 8K; body=%s", got, upCaptured)
		}
		if got := ojson.GetBytesNoCopy(upCaptured, "generationConfig.imageConfig.task").String(); got != "UPSCALE" {
			t.Fatalf("upscale task = %q, want UPSCALE; body=%s", got, upCaptured)
		}
	})
}

func TestAntigravityImagesGenerationsNanoBanana3(t *testing.T) {
	const (
		modelID = "gemini-nano-banana-3"
		pngB64  = "UE5HX0FHX05CMw=="
	)
	var (
		mu             sync.Mutex
		capturedPaths  []string
		capturedBodies [][]byte
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		capturedPaths = append(capturedPaths, r.URL.Path)
		capturedBodies = append(capturedBodies, raw)
		mu.Unlock()

		candCount := ojson.GetBytesNoCopy(raw, "request.generationConfig.candidateCount").Int()
		task := ojson.GetBytesNoCopy(raw, "request.generationConfig.imageConfig.task").String()
		w.Header().Set("Content-Type", "text/event-stream")
		switch {
		case candCount >= 2:
			_, _ = io.WriteString(w, `data: {"response":{"candidates":[{"index":0,"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"`+pngB64+`"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":20,"totalTokenCount":28},"modelVersion":"`+modelID+`","responseId":"resp_ag_img_multi"}}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"response":{"candidates":[{"index":1,"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/svg+xml","data":"PHN2Zz48L3N2Zz4="}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":40,"totalTokenCount":48},"modelVersion":"`+modelID+`","responseId":"resp_ag_img_multi"}}`+"\n\n")
		case task == "SVG_LAYERING":
			_, _ = io.WriteString(w, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"`+pngB64+`"}},{"inlineData":{"mimeType":"image/svg+xml","data":"PHN2Zz48L3N2Zz4="}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":30,"totalTokenCount":38},"modelVersion":"`+modelID+`","responseId":"resp_ag_img_svg"}}`+"\n\n")
		default:
			sseFrame := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"` + pngB64 + `"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":20,"totalTokenCount":28},"modelVersion":"` + modelID + `","responseId":"resp_ag_img_nb3"}}` + "\n\n"
			_, _ = io.WriteString(w, sseFrame)
		}
	}))
	defer upstream.Close()

	cfg := &internalconfig.Config{SDKConfig: sdkconfig.SDKConfig{}}
	exec := runtimeexecutor.NewAntigravityExecutor(cfg)
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(exec)

	auth := &coreauth.Auth{
		ID:       "antigravity-nb3-images-test-auth",
		Provider: "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "token-ag-img",
			"refresh_token": "refresh-ag-img",
			"project_id":    "project-ag-img",
			"expired":       "2099-01-01T00:00:00Z",
		},
		Attributes: map[string]string{
			"base_url": upstream.URL,
		},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register: %v", errRegister)
	}

	prefixedAuth := &coreauth.Auth{
		ID:       "antigravity-nb3-images-prefixed-test-auth",
		Provider: "antigravity",
		Prefix:   "antigravity",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "token-ag-img-prefixed",
			"refresh_token": "refresh-ag-img-prefixed",
			"project_id":    "project-ag-img",
			"expired":       "2099-01-01T00:00:00Z",
		},
		Attributes: map[string]string{
			"base_url": upstream.URL,
		},
	}
	if _, errRegister := manager.Register(context.Background(), prefixedAuth); errRegister != nil {
		t.Fatalf("manager.Register(prefixed): %v", errRegister)
	}

	workPrefixedAuth := &coreauth.Auth{
		ID:       "antigravity-nb3-images-work-prefixed-test-auth",
		Provider: "antigravity",
		Prefix:   "work",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "token-ag-img-work",
			"refresh_token": "refresh-ag-img-work",
			"project_id":    "project-ag-img",
			"expired":       "2099-01-01T00:00:00Z",
		},
		Attributes: map[string]string{
			"base_url": upstream.URL,
		},
	}
	if _, errRegister := manager.Register(context.Background(), workPrefixedAuth); errRegister != nil {
		t.Fatalf("manager.Register(workPrefixed): %v", errRegister)
	}

	// Simulate a live Antigravity descriptor that omits SupportedOutputModalities
	// so static [antigravity] fallback is exercised end-to-end.
	modelRegistry := registry.GetGlobalRegistry()
	modelRegistry.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{
		{
			ID:      modelID,
			Object:  "model",
			OwnedBy: "antigravity",
			Type:    "antigravity",
			Name:    modelID,
		},
	})
	modelRegistry.RegisterClient(prefixedAuth.ID, prefixedAuth.Provider, []*registry.ModelInfo{
		{
			ID:      "antigravity/" + modelID,
			Object:  "model",
			OwnedBy: "antigravity",
			Type:    "antigravity",
			Name:    modelID,
		},
	})
	modelRegistry.RegisterClient(workPrefixedAuth.ID, workPrefixedAuth.Provider, []*registry.ModelInfo{
		{
			ID:                        "work/gemini-future-banana-9",
			Object:                    "model",
			OwnedBy:                   "antigravity",
			Type:                      "antigravity",
			Name:                      "gemini-future-banana-9",
			SupportedOutputModalities: []string{"text", "image"},
		},
	})
	manager.RefreshSchedulerEntry(auth.ID)
	manager.RefreshSchedulerEntry(prefixedAuth.ID)
	manager.RefreshSchedulerEntry(workPrefixedAuth.ID)
	t.Cleanup(func() {
		modelRegistry.UnregisterClient(auth.ID)
		modelRegistry.UnregisterClient(prefixedAuth.ID)
		modelRegistry.UnregisterClient(workPrefixedAuth.ID)
	})

	handler := NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
	for _, tc := range []struct {
		model           string
		wantImageConfig bool
	}{
		{model: modelID, wantImageConfig: true},
		{model: "antigravity/" + modelID, wantImageConfig: true},
		{model: "work/gemini-future-banana-9", wantImageConfig: false},
	} {
		t.Run(tc.model, func(t *testing.T) {
			body := strings.NewReader(`{"model":"` + tc.model + `","prompt":"A minimalist banana icon","size":"1920x1080"}`)
			resp := performImagesEndpointRequest(t, imagesGenerationsPath, "application/json", body, handler.ImagesGenerations)
			if resp.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", resp.Code, resp.Body.String())
			}
			if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "data.0.b64_json").String(); got != pngB64 {
				t.Fatalf("data[0].b64_json = %q, want %q; body=%s", got, pngB64, resp.Body.String())
			}
			mu.Lock()
			lastPath := capturedPaths[len(capturedPaths)-1]
			lastBody := capturedBodies[len(capturedBodies)-1]
			mu.Unlock()
			if !strings.Contains(lastPath, "streamGenerateContent") {
				t.Fatalf("upstream path = %q, want streamGenerateContent via executeClaudeNonStream", lastPath)
			}
			if got := ojson.GetBytesNoCopy(lastBody, "requestType").String(); got != "image_gen" {
				t.Fatalf("requestType = %q, want image_gen; body=%s", got, lastBody)
			}
			if got := ojson.GetBytesNoCopy(lastBody, "requestId").String(); !strings.HasPrefix(got, "image_gen/") {
				t.Fatalf("requestId = %q, want image_gen/ prefix; body=%s", got, lastBody)
			}
			if tc.wantImageConfig && !ojson.GetBytesNoCopy(lastBody, "request.generationConfig.imageConfig").IsObject() {
				t.Fatalf("missing request.generationConfig.imageConfig; body=%s", lastBody)
			}
		})
	}

	t.Run("multi-candidate n=2 non-stream preserves both images", func(t *testing.T) {
		body := strings.NewReader(`{"model":"` + modelID + `","prompt":"Two banana badges","n":2}`)
		resp := performImagesEndpointRequest(t, imagesGenerationsPath, "application/json", body, handler.ImagesGenerations)
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", resp.Code, resp.Body.String())
		}
		data := ojson.GetBytesNoCopy(resp.Body.Bytes(), "data").Array()
		if len(data) != 2 {
			t.Fatalf("len(data) = %d, want 2; body=%s", len(data), resp.Body.String())
		}
		if got := data[0].Get("b64_json").String(); got != pngB64 {
			t.Fatalf("data[0].b64_json = %q, want %q", got, pngB64)
		}
		if got := data[1].Get("b64_json").String(); got != "PHN2Zz48L3N2Zz4=" {
			t.Fatalf("data[1].b64_json = %q, want SVG base64", got)
		}
	})

	t.Run("edits with mask, SVG_LAYERING, 1920x1080, and thinking suffix", func(t *testing.T) {
		body := strings.NewReader(`{"model":"` + modelID + `(high)","prompt":"Make background transparent","image":"data:image/png;base64,SU1BR0U=","mask":{"image_url":"data:image/png;base64,TUFTSw=="},"size":"1920x1080","background":"transparent","task":"SVG_LAYERING"}`)
		resp := performImagesEndpointRequest(t, imagesEditsPath, "application/json", body, handler.ImagesEdits)
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", resp.Code, resp.Body.String())
		}
		data := ojson.GetBytesNoCopy(resp.Body.Bytes(), "data").Array()
		if len(data) != 2 {
			t.Fatalf("len(data) = %d, want 2 (png + svg); body=%s", len(data), resp.Body.String())
		}
		mu.Lock()
		lastBody := capturedBodies[len(capturedBodies)-1]
		mu.Unlock()
		if got := ojson.GetBytesNoCopy(lastBody, "requestType").String(); got != "image_gen" {
			t.Fatalf("edits requestType = %q, want image_gen; body=%s", got, lastBody)
		}
		if got := ojson.GetBytesNoCopy(lastBody, "request.generationConfig.imageConfig.imageSize").String(); got != "1920x1080" {
			t.Fatalf("edits imageSize = %q, want 1920x1080; body=%s", got, lastBody)
		}
		if got := ojson.GetBytesNoCopy(lastBody, "request.generationConfig.thinkingConfig.thinkingLevel").String(); !strings.EqualFold(got, "HIGH") {
			t.Fatalf("edits thinkingLevel = %q, want HIGH; body=%s", got, lastBody)
		}
	})

	t.Run("streaming generations emits image_generation.completed", func(t *testing.T) {
		body := strings.NewReader(`{"model":"` + modelID + `","prompt":"A streaming banana","stream":true}`)
		resp := performImagesEndpointRequest(t, imagesGenerationsPath, "application/json", body, handler.ImagesGenerations)
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", resp.Code, resp.Body.String())
		}
		if !strings.Contains(resp.Body.String(), "image_generation.completed") || !strings.Contains(resp.Body.String(), pngB64) {
			t.Fatalf("stream response missing completed event or image payload: %s", resp.Body.String())
		}
	})
}

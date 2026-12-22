package chat_completions

import (
	"context"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestOpenAIRequestToGeminiNanoBanana3ImageConfig(t *testing.T) {
	raw := []byte(`{
		"model": "gemini-nano-banana-3",
		"modalities": ["text", "image"],
		"image_config": {
			"image_size": "8k",
			"background": "transparent",
			"task": "svg_layering",
			"output_format": "png",
			"output_compression": 92,
			"person_generation": "ALLOW_ADULT"
		},
		"messages": [{"role": "user", "content": "Create a layered logo"}]
	}`)

	out, errConvert := ConvertOpenAIRequestToGemini("gemini-nano-banana-3", raw, false)
	if errConvert != nil {
		t.Fatalf("ConvertOpenAIRequestToGemini() error = %v", errConvert)
	}

	if got := ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.imageSize").String(); got != "8K" {
		t.Fatalf("imageSize = %q, want 8K; out=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.background").String(); got != "TRANSPARENT" {
		t.Fatalf("background = %q, want TRANSPARENT; out=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.task").String(); got != "SVG_LAYERING" {
		t.Fatalf("task = %q, want SVG_LAYERING; out=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.imageOutputOptions.mimeType").String(); got != "image/png" {
		t.Fatalf("imageOutputOptions.mimeType = %q, want image/png; out=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.imageOutputOptions.compressionQuality").Int(); got != 92 {
		t.Fatalf("imageOutputOptions.compressionQuality = %d, want 92; out=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.personGeneration").String(); got != "ALLOW_ADULT" {
		t.Fatalf("personGeneration = %q, want ALLOW_ADULT; out=%s", got, out)
	}
}

func TestOpenAIRequestToGeminiNanoBanana3CustomDimensions(t *testing.T) {
	raw := []byte(`{
		"model": "gemini-nano-banana-3",
		"image_config": {
			"width": 1920,
			"height": 1080,
			"background": "opaque",
			"task": "UPSCALE"
		},
		"messages": [{"role": "user", "content": "Upscale"}]
	}`)

	out, errConvert := ConvertOpenAIRequestToGemini("gemini-nano-banana-3", raw, false)
	if errConvert != nil {
		t.Fatalf("ConvertOpenAIRequestToGemini() error = %v", errConvert)
	}

	if got := ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.imageSize").String(); got != "1920x1080" {
		t.Fatalf("imageSize = %q, want 1920x1080; out=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.background").String(); got != "OPAQUE" {
		t.Fatalf("background = %q, want OPAQUE; out=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.task").String(); got != "UPSCALE" {
		t.Fatalf("task = %q, want UPSCALE; out=%s", got, out)
	}
}

func TestGeminiResponseToOpenAIStreamMultiChunkSVGAndPNGIndices(t *testing.T) {
	ctx := context.Background()
	var param any

	chunkThought := []byte(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"RFJBRlQ="}}]}}],"cpaUsageMetadata":{"promptTokenCount":10},"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3"}`)
	if out := ConvertGeminiResponseToOpenAI(ctx, "gemini-nano-banana-3", nil, nil, chunkThought, &param); len(out) != 0 {
		t.Fatalf("thought draft image must be skipped, got %d chunks: %s", len(out), out[0])
	}

	chunk1 := []byte(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"UE5HX1BSRVZJRVc="}}]}}],"cpaUsageMetadata":{"promptTokenCount":10},"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3"}`)
	out1 := ConvertGeminiResponseToOpenAI(ctx, "gemini-nano-banana-3", nil, nil, chunk1, &param)
	if len(out1) != 1 {
		t.Fatalf("chunk1 emitted %d chunks, want 1", len(out1))
	}
	if got := ojson.GetBytesNoCopy(out1[0], "choices.0.delta.images.0.index").Int(); got != 0 {
		t.Fatalf("chunk1 image index = %d, want 0; payload=%s", got, out1[0])
	}
	if got := ojson.GetBytesNoCopy(out1[0], "choices.0.delta.images.0.image_url.url").String(); got != "data:image/png;base64,UE5HX1BSRVZJRVc=" {
		t.Fatalf("chunk1 url = %q, want png preview", got)
	}

	chunk2 := []byte(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/svg+xml","data":"PHN2Zz48L3N2Zz4="}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":100,"totalTokenCount":110},"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3"}`)
	out2 := ConvertGeminiResponseToOpenAI(ctx, "gemini-nano-banana-3", nil, nil, chunk2, &param)
	if len(out2) != 2 {
		t.Fatalf("chunk2 emitted %d chunks, want 2", len(out2))
	}
	if got := ojson.GetBytesNoCopy(out2[0], "choices.0.delta.images.0.index").Int(); got != 1 {
		t.Fatalf("chunk2 image index = %d, want 1 across stream chunks; payload=%s", got, out2[0])
	}
	if got := ojson.GetBytesNoCopy(out2[0], "choices.0.delta.images.0.image_url.url").String(); got != "data:image/svg+xml;base64,PHN2Zz48L3N2Zz4=" {
		t.Fatalf("chunk2 url = %q, want svg data URL", got)
	}
}

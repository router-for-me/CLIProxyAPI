package responses

import (
	"context"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestOpenAIResponsesRequestToGeminiNanoBanana3ImageToolAndConfig(t *testing.T) {
	raw := []byte(`{
		"model": "gemini-nano-banana-3",
		"input": [
			{
				"type": "message",
				"role": "user",
				"content": [
					{"type": "input_text", "text": "Replace the background with studio lighting"},
					{"type": "input_image", "image_url": "data:image/png;base64,SU1BR0Ux"}
				]
			}
		],
		"tools": [
			{
				"type": "image_generation",
				"size": "1920x1080",
				"background": "transparent",
				"task": "SVG_LAYERING",
				"output_format": "png",
				"output_compression": 95,
				"n": 2,
				"input_image_mask": {
					"image_url": "data:image/png;base64,TUFTSw=="
				}
			}
		],
		"tool_choice": {"type": "image_generation"}
	}`)

	out, errConvert := ConvertOpenAIResponsesRequestToGemini("gemini-nano-banana-3", raw, false)
	if errConvert != nil {
		t.Fatalf("ConvertOpenAIResponsesRequestToGemini() error = %v", errConvert)
	}

	if got := ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.imageSize").String(); got != "1920x1080" {
		t.Fatalf("imageSize = %q, want 1920x1080; out=%s", got, out)
	}
	if ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.aspectRatio").Exists() {
		t.Fatalf("aspectRatio should not be synthesized when custom WIDTHxHEIGHT imageSize is used; out=%s", out)
	}
	if got := ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.background").String(); got != "TRANSPARENT" {
		t.Fatalf("background = %q, want TRANSPARENT; out=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.task").String(); got != "SVG_LAYERING" {
		t.Fatalf("task = %q, want SVG_LAYERING; out=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.imageOutputOptions.mimeType").String(); got != "image/png" {
		t.Fatalf("mimeType = %q, want image/png; out=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "generationConfig.imageConfig.imageOutputOptions.compressionQuality").Int(); got != 95 {
		t.Fatalf("compressionQuality = %d, want 95; out=%s", got, out)
	}
	if got := ojson.GetBytesNoCopy(out, "generationConfig.candidateCount").Int(); got != 2 {
		t.Fatalf("candidateCount = %d, want 2; out=%s", got, out)
	}
	mods := ojson.GetBytesNoCopy(out, "generationConfig.responseModalities").Array()
	if len(mods) != 1 || mods[0].String() != "IMAGE" {
		t.Fatalf("responseModalities = %s, want [IMAGE]; out=%s", ojson.GetBytesNoCopy(out, "generationConfig.responseModalities").Raw, out)
	}

	parts := ojson.GetBytesNoCopy(out, "contents.0.parts").Array()
	if len(parts) != 3 {
		t.Fatalf("len(contents.0.parts) = %d, want 3 (text + image + mask); out=%s", len(parts), out)
	}
	if got := parts[1].Get("imageMetadata.referenceType").String(); got != "BASE_IMAGE" {
		t.Fatalf("base image referenceType = %q, want BASE_IMAGE; out=%s", got, out)
	}
	maskData := parts[2].Get("inline_data.data").String()
	if maskData == "" {
		maskData = parts[2].Get("inlineData.data").String()
	}
	if maskData != "TUFTSw==" {
		t.Fatalf("mask inlineData.data = %q, want TUFTSw==; out=%s", maskData, out)
	}
	if got := parts[2].Get("imageMetadata.referenceType").String(); got != "MASK" {
		t.Fatalf("mask referenceType = %q, want MASK; out=%s", got, out)
	}
}

func TestOpenAIResponsesRequestToGeminiImageMaskRemoteAndInvalid(t *testing.T) {
	t.Run("remote gs mask becomes fileData with MASK metadata", func(t *testing.T) {
		raw := []byte(`{
			"model": "gemini-nano-banana-3",
			"input": [{
				"type": "message",
				"role": "user",
				"content": [
					{"type": "input_text", "text": "Replace background"},
					{"type": "input_image", "image_url": "gs://bucket/base.png"}
				]
			}],
			"tools": [{
				"type": "image_generation",
				"input_image_mask": {"image_url": "gs://bucket/mask.png"}
			}],
			"tool_choice": {"type": "image_generation"}
		}`)
		out, errConvert := ConvertOpenAIResponsesRequestToGemini("gemini-nano-banana-3", raw, false)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToGemini() error = %v", errConvert)
		}
		parts := ojson.GetBytesNoCopy(out, "contents.0.parts").Array()
		if len(parts) != 3 {
			t.Fatalf("len(parts) = %d, want 3; out=%s", len(parts), out)
		}
		if got := parts[1].Get("imageMetadata.referenceType").String(); got != "BASE_IMAGE" {
			t.Fatalf("base image referenceType = %q, want BASE_IMAGE; out=%s", got, out)
		}
		maskURI := parts[2].Get("fileData.fileUri").String()
		if maskURI == "" {
			maskURI = parts[2].Get("file_data.file_uri").String()
		}
		if maskURI != "gs://bucket/mask.png" {
			t.Fatalf("mask fileUri = %q, want gs://bucket/mask.png; out=%s", maskURI, out)
		}
		if got := parts[2].Get("imageMetadata.referenceType").String(); got != "MASK" {
			t.Fatalf("mask referenceType = %q, want MASK; out=%s", got, out)
		}
	})

	t.Run("invalid explicit mask returns 400 error instead of silent drop", func(t *testing.T) {
		baseInput := `[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,QkFTRQ=="}]}]`
		cases := []struct {
			name  string
			input string
			mask  string
		}{
			{name: "empty data URL", input: baseInput, mask: `{"image_url": "data:image/png;base64,"}`},
			{name: "unsupported file_id", input: baseInput, mask: `{"file_id": "file_123"}`},
			{name: "empty mask object", input: baseInput, mask: `{}`},
			{name: "image_url empty object", input: baseInput, mask: `{"image_url": {}}`},
			{name: "image_url.url non-string", input: baseInput, mask: `{"image_url": {"url": 123}}`},
			{name: "invalid raw base64", input: baseInput, mask: `{"image_url": "not-valid-base64!!!"}`},
			{name: "string input without base image", input: `"Edit without base image"`, mask: `{"image_url": "data:image/png;base64,TUFTSw=="}`},
			{name: "text-only array input without base image", input: `[{"type":"message","role":"user","content":[{"type":"input_text","text":"Edit without base image"}]}]`, mask: `{"image_url": "data:image/png;base64,TUFTSw=="}`},
			{name: "null input without base image", input: `null`, mask: `{"image_url": "data:image/png;base64,TUFTSw=="}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(`{"model":"gemini-nano-banana-3","input":` + tc.input + `,"tools":[{"type":"image_generation","input_image_mask":` + tc.mask + `}]}`)
				_, errConvert := ConvertOpenAIResponsesRequestToGemini("gemini-nano-banana-3", raw, false)
				if errConvert == nil {
					t.Fatal("expected error for invalid explicit input_image_mask, got nil")
				}
				if sc, ok := errConvert.(interface{ StatusCode() int }); !ok || sc.StatusCode() != 400 {
					t.Fatalf("error = %v, want 400 status error", errConvert)
				}
			})
		}
		t.Run("missing input without base image", func(t *testing.T) {
			raw := []byte(`{"model":"gemini-nano-banana-3","tools":[{"type":"image_generation","input_image_mask":{"image_url":"data:image/png;base64,TUFTSw=="}}]}`)
			_, errConvert := ConvertOpenAIResponsesRequestToGemini("gemini-nano-banana-3", raw, false)
			if errConvert == nil {
				t.Fatal("expected error for missing input with explicit mask, got nil")
			}
			if sc, ok := errConvert.(interface{ StatusCode() int }); !ok || sc.StatusCode() != 400 {
				t.Fatalf("error = %v, want 400 status error", errConvert)
			}
		})
	})

	t.Run("multi-image edit with mask tags only the first input image as BASE_IMAGE", func(t *testing.T) {
		raw := []byte(`{
			"model": "gemini-nano-banana-3",
			"input": [{"type":"message","role":"user","content":[
				{"type":"input_text","text":"Blend style from ref into base"},
				{"type":"input_image","image_url":"data:image/png;base64,QkFTRTE="},
				{"type":"input_image","image_url":"data:image/png;base64,UkVGMg=="}
			]}],
			"tools": [{"type":"image_generation","input_image_mask":{"image_url":"data:image/png;base64,TUFTSw=="}}]
		}`)
		out, errConvert := ConvertOpenAIResponsesRequestToGemini("gemini-nano-banana-3", raw, false)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToGemini() error = %v", errConvert)
		}
		parts := ojson.GetBytesNoCopy(out, "contents.0.parts").Array()
		if len(parts) != 4 {
			t.Fatalf("len(parts) = %d, want 4 (text + base + ref + mask); out=%s", len(parts), out)
		}
		if got := parts[1].Get("imageMetadata.referenceType").String(); got != "BASE_IMAGE" {
			t.Fatalf("parts[1] (first image) referenceType = %q, want BASE_IMAGE; out=%s", got, out)
		}
		if parts[2].Get("imageMetadata.referenceType").Exists() {
			t.Fatalf("parts[2] (second reference image) must not be tagged BASE_IMAGE; out=%s", out)
		}
		if got := parts[3].Get("imageMetadata.referenceType").String(); got != "MASK" {
			t.Fatalf("parts[3] referenceType = %q, want MASK; out=%s", got, out)
		}
	})

	t.Run("binary mask copies BASE_IMAGE from earlier user turn into active edit turn paired with MASK", func(t *testing.T) {
		raw := []byte(`{
			"model": "gemini-nano-banana-3",
			"input": [
				{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,QkFTRQ=="}]},
				{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Got it."}]},
				{"type":"message","role":"user","content":[{"type":"input_text","text":"Apply mask now"}]}
			],
			"tools": [{"type":"image_generation","input_image_mask":{"image_url":"data:image/png;base64,TUFTSw=="}}]
		}`)
		out, errConvert := ConvertOpenAIResponsesRequestToGemini("gemini-nano-banana-3", raw, false)
		if errConvert != nil {
			t.Fatalf("ConvertOpenAIResponsesRequestToGemini() error = %v", errConvert)
		}
		if ojson.GetBytesNoCopy(out, "contents.0.parts.0.imageMetadata.referenceType").Exists() {
			t.Fatalf("historical turn must stay untagged without lone BASE_IMAGE; out=%s", out)
		}
		lastParts := ojson.GetBytesNoCopy(out, "contents.2.parts").Array()
		if len(lastParts) != 3 {
			t.Fatalf("len(contents[2].parts) = %d, want 3 (text + cloned BASE_IMAGE + MASK); out=%s", len(lastParts), out)
		}
		if got := lastParts[1].Get("imageMetadata.referenceType").String(); got != "BASE_IMAGE" || lastParts[1].Get("inline_data.data").String() != "QkFTRQ==" {
			t.Fatalf("contents[2].parts[1] = %s, want cloned BASE_IMAGE QkFTRQ==", lastParts[1].Raw)
		}
		if got := lastParts[2].Get("imageMetadata.referenceType").String(); got != "MASK" {
			t.Fatalf("contents[2].parts[2].imageMetadata.referenceType = %q, want MASK; out=%s", got, out)
		}
	})
}

func TestOpenAIResponsesRequestToGeminiImageGenerationGating(t *testing.T) {
	cases := []struct {
		name       string
		model      string
		toolChoice string
	}{
		{name: "tool_choice none", model: "gemini-nano-banana-3", toolChoice: `"none"`},
		{name: "tool_choice forced function", model: "gemini-nano-banana-3", toolChoice: `{"type":"function","name":"get_weather"}`},
		{name: "tool_choice allowed_tools excludes image_generation", model: "gemini-nano-banana-3", toolChoice: `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"get_weather"}]}`},
		{name: "text-only gemini model rejects image_generation mapping", model: "gemini-2.5-flash", toolChoice: `"auto"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{
				"model": "` + tc.model + `",
				"input": [{"type":"message","role":"user","content":[{"type":"input_text","text":"Hello"}]}],
				"tools": [
					{"type":"function","name":"get_weather","parameters":{"type":"object"}},
					{"type":"image_generation","size":"1920x1080","input_image_mask":{"image_url":"data:image/png;base64,TUFTSw=="}}
				],
				"tool_choice": ` + tc.toolChoice + `
			}`)
			out, errConvert := ConvertOpenAIResponsesRequestToGemini(tc.model, raw, false)
			if errConvert != nil {
				t.Fatalf("ConvertOpenAIResponsesRequestToGemini() error = %v", errConvert)
			}
			if ojson.GetBytesNoCopy(out, "generationConfig.imageConfig").Exists() {
				t.Fatalf("unexpected generationConfig.imageConfig: out=%s", out)
			}
			if ojson.GetBytesNoCopy(out, "generationConfig.responseModalities").Exists() {
				t.Fatalf("unexpected generationConfig.responseModalities: out=%s", out)
			}
			if parts := ojson.GetBytesNoCopy(out, "contents.0.parts").Array(); len(parts) != 1 {
				t.Fatalf("expected only text part (no mask appended), got %d parts: out=%s", len(parts), out)
			}
		})
	}
}

func TestConvertGeminiResponseToOpenAIResponsesPreservesSVGAndPNG(t *testing.T) {
	ctx := context.Background()

	t.Run("non-stream", func(t *testing.T) {
		raw := []byte(`{
			"candidates": [{
				"content": {
					"role": "model",
					"parts": [
						{"thought": true, "inlineData": {"mimeType": "image/png", "data": "RFJBRlQ="}},
						{"inlineData": {"mimeType": "image/png", "data": "UE5HX1BSRVZJRVc="}},
						{"inlineData": {"mimeType": "image/svg+xml", "data": "PHN2Zz48L3N2Zz4="}}
					]
				},
				"finishReason": "STOP"
			}],
			"usageMetadata": {"promptTokenCount": 5, "candidatesTokenCount": 50, "totalTokenCount": 55},
			"modelVersion": "gemini-nano-banana-3",
			"responseId": "resp_nb3_svg"
		}`)

		out := ConvertGeminiResponseToOpenAIResponsesNonStream(ctx, "gemini-nano-banana-3", nil, nil, raw, nil)
		items := ojson.GetBytesNoCopy(out, "output").Array()
		if len(items) != 2 {
			t.Fatalf("len(output) = %d, want 2 (png + svg); out=%s", len(items), out)
		}
		if items[0].Get("type").String() != "image_generation_call" || items[0].Get("output_format").String() != "png" || items[0].Get("result").String() != "UE5HX1BSRVZJRVc=" {
			t.Fatalf("output[0] = %s, want png image_generation_call", items[0].Raw)
		}
		if items[1].Get("type").String() != "image_generation_call" || items[1].Get("output_format").String() != "svg" || items[1].Get("result").String() != "PHN2Zz48L3N2Zz4=" {
			t.Fatalf("output[1] = %s, want svg image_generation_call", items[1].Raw)
		}
	})

	t.Run("stream", func(t *testing.T) {
		var param any
		lines := []string{
			`data: {"candidates":[{"content":{"role":"model","parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"RFJBRlQ="}}]}}],"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3_stream"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"UE5HX1BSRVZJRVc="}}]}}],"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3_stream"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/svg+xml; charset=utf-8","data":"PHN2Zz48L3N2Zz4="}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":50,"totalTokenCount":55},"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3_stream"}`,
		}
		var events [][]byte
		for _, line := range lines {
			events = append(events, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", nil, nil, []byte(line), &param)...)
		}
		events = append(events, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", nil, nil, []byte("[DONE]"), &param)...)

		var completedOutput ojson.Result
		for _, ev := range events {
			event, data := parseSSEEvent(t, ev)
			if event == "response.completed" {
				completedOutput = data.Get("response.output")
			}
		}
		items := completedOutput.Array()
		if len(items) != 2 {
			t.Fatalf("completed output len = %d, want 2; events=%s", len(items), string(eventsToString(events)))
		}
		if items[0].Get("output_format").String() != "png" || items[1].Get("output_format").String() != "svg" {
			t.Fatalf("completed output formats = [%q, %q], want [png, svg]; output=%s", items[0].Get("output_format").String(), items[1].Get("output_format").String(), completedOutput.Raw)
		}
		if items[1].Get("result").String() != "PHN2Zz48L3N2Zz4=" {
			t.Fatalf("svg result = %q, want PHN2Zz48L3N2Zz4=", items[1].Get("result").String())
		}
	})

	t.Run("stream multi-candidate in single frame preserves all candidates", func(t *testing.T) {
		var param any
		frame := `data: {"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"Q0FORDA="}}]},"finishReason":"STOP"},{"content":{"role":"model","parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"RFJBRlQ="}},{"inlineData":{"mimeType":"image/svg+xml","data":"Q0FORDE="}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":20,"totalTokenCount":24},"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3_multicand"}`
		var events [][]byte
		events = append(events, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", nil, nil, []byte(frame), &param)...)
		events = append(events, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", nil, nil, []byte("[DONE]"), &param)...)

		var completedOutput ojson.Result
		for _, ev := range events {
			event, data := parseSSEEvent(t, ev)
			if event == "response.completed" {
				completedOutput = data.Get("response.output")
			}
		}
		items := completedOutput.Array()
		if len(items) != 2 {
			t.Fatalf("completed output len = %d, want 2 (cand0 + cand1); events=%s", len(items), string(eventsToString(events)))
		}
		if items[0].Get("result").String() != "Q0FORDA=" || items[0].Get("output_format").String() != "png" {
			t.Fatalf("output[0] = %s, want Q0FORDA= png", items[0].Raw)
		}
		if items[1].Get("result").String() != "Q0FORDE=" || items[1].Get("output_format").String() != "svg" {
			t.Fatalf("output[1] = %s, want Q0FORDE= svg", items[1].Raw)
		}
	})

	t.Run("stream multi-candidate across separate frames defers completion and dedups by candidate.index", func(t *testing.T) {
		var param any
		reqJSON := []byte(`{"generationConfig":{"candidateCount":2}}`)
		frame1 := `data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"Q0FORDA="}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":10,"totalTokenCount":14},"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3_split"}`
		frame2 := `data: {"candidates":[{"index":1,"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/svg+xml","data":"Q0FORDE="}}]}}],"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3_split"}`
		frame3 := `data: {"candidates":[{"index":1,"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/svg+xml","data":"Q0FORDE="}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":20,"totalTokenCount":24},"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3_split"}`

		ev1 := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", nil, reqJSON, []byte(frame1), &param)
		for _, ev := range ev1 {
			if name, _ := parseSSEEvent(t, ev); name == "response.completed" {
				t.Fatalf("response.completed emitted prematurely after candidate 0 finished before candidate 1 arrived: %s", string(eventsToString(ev1)))
			}
		}
		ev2 := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", nil, reqJSON, []byte(frame2), &param)
		ev3 := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", nil, reqJSON, []byte(frame3), &param)
		ev4 := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", nil, reqJSON, []byte("[DONE]"), &param)

		allEvents := append(append(append(ev1, ev2...), ev3...), ev4...)
		completedCount := 0
		var completedOutput ojson.Result
		for _, ev := range allEvents {
			name, data := parseSSEEvent(t, ev)
			if name == "response.completed" {
				completedCount++
				completedOutput = data.Get("response.output")
			}
		}
		if completedCount != 1 {
			t.Fatalf("completedCount = %d, want 1", completedCount)
		}
		items := completedOutput.Array()
		if len(items) != 2 {
			t.Fatalf("completed output len = %d, want 2 (deduped cand0 + cand1); output=%s", len(items), completedOutput.Raw)
		}
		if items[0].Get("result").String() != "Q0FORDA=" || items[0].Get("output_format").String() != "png" {
			t.Fatalf("output[0] = %s, want Q0FORDA= png", items[0].Raw)
		}
		if items[1].Get("result").String() != "Q0FORDE=" || items[1].Get("output_format").String() != "svg" {
			t.Fatalf("output[1] = %s, want Q0FORDE= svg", items[1].Raw)
		}
	})

	t.Run("stream Antigravity wrapped candidateCount=2 override defers completion and uses primary candidate finishReason regardless of arrival order", func(t *testing.T) {
		origReq := []byte(`{"model":"gemini-nano-banana-3","input":"Draw two icons","tools":[{"type":"image_generation"}]}`)
		upstreamWrappedReq := []byte(`{"model":"gemini-nano-banana-3","request":{"contents":[{"role":"user","parts":[{"text":"Draw two icons"}]}],"generationConfig":{"candidateCount":2}}}`)
		cand0Frame := `data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"Q0FORDA="}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":10,"totalTokenCount":14},"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3_ag"}`
		cand1Frame := `data: {"candidates":[{"index":1,"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/svg+xml","data":"Q0FORDE="}}]},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":20,"totalTokenCount":24},"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3_ag"}`

		for _, tc := range []struct {
			name   string
			frames []string
		}{
			{name: "cand0 STOP then cand1 MAX_TOKENS", frames: []string{cand0Frame, cand1Frame}},
			{name: "cand1 MAX_TOKENS then cand0 STOP", frames: []string{cand1Frame, cand0Frame}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var param any
				ev1 := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", origReq, upstreamWrappedReq, []byte(tc.frames[0]), &param)
				for _, ev := range ev1 {
					if name, _ := parseSSEEvent(t, ev); name == "response.completed" || name == "response.incomplete" {
						t.Fatalf("terminal event %s emitted prematurely on first frame", name)
					}
				}
				ev2 := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", origReq, upstreamWrappedReq, []byte(tc.frames[1]), &param)
				ev3 := ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", origReq, upstreamWrappedReq, []byte("[DONE]"), &param)

				all := append(append(ev1, ev2...), ev3...)
				var terminalEvent string
				var completedOutput ojson.Result
				for _, ev := range all {
					name, data := parseSSEEvent(t, ev)
					if name == "response.completed" || name == "response.incomplete" {
						terminalEvent = name
						completedOutput = data.Get("response.output")
					}
				}
				if terminalEvent != "response.completed" {
					t.Fatalf("terminalEvent = %q, want response.completed (matching primary candidate 0 STOP)", terminalEvent)
				}
				if len(completedOutput.Array()) != 2 {
					t.Fatalf("completed output len = %d, want 2; output=%s", len(completedOutput.Array()), completedOutput.Raw)
				}
			})
		}
	})

	t.Run("stream replayed two-image candidate 0 frame does not duplicate images", func(t *testing.T) {
		var param any
		replayFrame := `data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"UE5HXzA="}},{"inlineData":{"mimeType":"image/svg+xml","data":"U1ZHXzE="}}]}}],"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3_replay"}`
		finalFrame := `data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"UE5HXzA="}},{"inlineData":{"mimeType":"image/svg+xml","data":"U1ZHXzE="}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":25,"totalTokenCount":30},"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3_replay"}`

		var all [][]byte
		all = append(all, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", nil, nil, []byte(replayFrame), &param)...)
		all = append(all, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", nil, nil, []byte(finalFrame), &param)...)
		all = append(all, ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", nil, nil, []byte("[DONE]"), &param)...)

		var completedOutput ojson.Result
		for _, ev := range all {
			name, data := parseSSEEvent(t, ev)
			if name == "response.completed" {
				completedOutput = data.Get("response.output")
			}
		}
		items := completedOutput.Array()
		if len(items) != 2 {
			t.Fatalf("replayed two-image frame produced %d items, want 2; output=%s", len(items), completedOutput.Raw)
		}
		if items[0].Get("result").String() != "UE5HXzA=" || items[1].Get("result").String() != "U1ZHXzE=" {
			t.Fatalf("unexpected replayed items: %s", completedOutput.Raw)
		}
	})

	t.Run("apply_patch stream receiving STOP without usage before EOF stays valid", func(t *testing.T) {
		var param any
		origReq := []byte(`{"model":"gemini-nano-banana-3","input":"hi","tools":[{"type":"apply_patch"}]}`)
		stopFrame := `data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}],"modelVersion":"gemini-nano-banana-3","responseId":"resp_nb3_eof"}`
		_ = ConvertGeminiResponseToOpenAIResponses(ctx, "gemini-nano-banana-3", origReq, nil, []byte(stopFrame), &param)
		st, ok := param.(*geminiToResponsesState)
		if !ok || st == nil {
			t.Fatalf("expected *geminiToResponsesState, got %T", param)
		}
		if st.FinishReason != "STOP" {
			t.Fatalf("st.FinishReason = %q, want STOP before waiting for usage", st.FinishReason)
		}
		if failedEvents := st.FinalizeToolInput(); len(failedEvents) != 0 {
			t.Fatalf("FinalizeToolInput() returned %d failure events on valid STOP-without-usage EOF: %s", len(failedEvents), string(eventsToString(failedEvents)))
		}
		if st.ToolInputError() != nil {
			t.Fatalf("st.ToolInputError() = %v, want nil", st.ToolInputError())
		}
	})
}

package interactions

import (
	"context"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestConvertInteractionsRequestToGemini_FunctionResultMultimodalMedia(t *testing.T) {
	const pngData = "iVBORw0KGgo="
	const jpgData = "/9j/4AAQSkZJRg=="
	const pdfData = "JVBERi0xLjQK"
	const wavData = "UklGRg=="

	type wantMedia struct {
		mimeType string
		data     string
	}

	tests := []struct {
		name         string
		resultJSON   string
		wantRespRaw  string
		wantParts    []wantMedia
		wantNoBase64 string
	}{
		{
			name:         "text and image array extracts inlineData and joins text",
			resultJSON:   `[{"type":"text","text":"pic.png"},{"type":"image","data":"` + pngData + `","mime_type":"image/png"}]`,
			wantRespRaw:  `{"result":"pic.png"}`,
			wantParts:    []wantMedia{{mimeType: "image/png", data: pngData}},
			wantNoBase64: pngData,
		},
		{
			name:         "image-only array sets empty result and extracts inlineData",
			resultJSON:   `[{"type":"image","data":"` + pngData + `","mime_type":"image/png"}]`,
			wantRespRaw:  `{"result":""}`,
			wantParts:    []wantMedia{{mimeType: "image/png", data: pngData}},
			wantNoBase64: pngData,
		},
		{
			name:         "single document object extracts inlineData",
			resultJSON:   `{"type":"document","data":"` + pdfData + `","mime_type":"application/pdf"}`,
			wantRespRaw:  `{"result":""}`,
			wantParts:    []wantMedia{{mimeType: "application/pdf", data: pdfData}},
			wantNoBase64: pdfData,
		},
		{
			name:         "multiple images preserve order and join multiple text blocks",
			resultJSON:   `[{"type":"text","text":"first"},{"type":"image","data":"` + pngData + `","mime_type":"image/png"},{"type":"text","text":"second"},{"type":"image","data":"` + jpgData + `","mimeType":"image/jpeg"}]`,
			wantRespRaw:  `{"result":"first\nsecond"}`,
			wantParts:    []wantMedia{{mimeType: "image/png", data: pngData}, {mimeType: "image/jpeg", data: jpgData}},
			wantNoBase64: pngData,
		},
		{
			name:         "mixed non-text JSON object and image preserves object response",
			resultJSON:   `[{"ok":true,"count":2},{"type":"image","data":"` + pngData + `","mime_type":"image/png"}]`,
			wantRespRaw:  `{"ok":true,"count":2}`,
			wantParts:    []wantMedia{{mimeType: "image/png", data: pngData}},
			wantNoBase64: pngData,
		},
		{
			name:         "mixed text non-text and image wraps remaining array under result",
			resultJSON:   `[{"type":"text","text":"note"},{"ok":true},{"type":"image","data":"` + pngData + `","mime_type":"image/png"}]`,
			wantRespRaw:  `{"result":[{"type":"text","text":"note"},{"ok":true}]}`,
			wantParts:    []wantMedia{{mimeType: "image/png", data: pngData}},
			wantNoBase64: pngData,
		},
		{
			name: "supports inlineData image_url input_audio file and data URL with params",
			resultJSON: `[` +
				`{"inlineData":{"mimeType":"image/png","data":"` + pngData + `"}},` +
				`{"type":"image_url","image_url":{"url":"DATA:image/jpeg;charset=utf-8;BASE64,` + jpgData + `"}},` +
				`{"type":"input_audio","input_audio":{"format":"wav","data":"` + wavData + `"}},` +
				`{"type":"file","file":{"filename":"doc.pdf","file_data":"data:application/pdf;base64,` + pdfData + `"}},` +
				`{"type":"image","uri":"data:image/png;base64,` + pngData + `"}` +
				`]`,
			wantRespRaw: `{"result":""}`,
			wantParts: []wantMedia{
				{mimeType: "image/png", data: pngData},
				{mimeType: "image/jpeg", data: jpgData},
				{mimeType: "audio/wav", data: wavData},
				{mimeType: "application/pdf", data: pdfData},
				{mimeType: "image/png", data: pngData},
			},
			wantNoBase64: pngData,
		},
		{
			name:        "text-only array preserves existing wrapping without parts",
			resultJSON:  `[{"type":"text","text":"ok"}]`,
			wantRespRaw: `{"result":[{"type":"text","text":"ok"}]}`,
		},
		{
			name:        "remote https uri stays in response without functionResponse.parts",
			resultJSON:  `[{"type":"image","uri":"https://example.com/a.png","mime_type":"image/png"}]`,
			wantRespRaw: `{"result":[{"type":"image","uri":"https://example.com/a.png","mime_type":"image/png"}]}`,
		},
		{
			name:        "structured object with non-string data is not misclassified as media",
			resultJSON:  `{"type":"document","mime_type":"application/json","data":{"title":"Spec"}}`,
			wantRespRaw: `{"type":"document","mime_type":"application/json","data":{"title":"Spec"}}`,
		},
		{
			name:        "structured object with sibling keys alongside inline_data is preserved",
			resultJSON:  `{"ok":true,"inline_data":{"mime_type":"image/png","data":"` + pngData + `"}}`,
			wantRespRaw: `{"ok":true,"inline_data":{"mime_type":"image/png","data":"` + pngData + `"}}`,
		},
		{
			name:         "single audio object with sample_rate and channels extracts inlineData",
			resultJSON:   `{"type":"audio","mime_type":"audio/wav","data":"` + wavData + `","sample_rate":16000,"channels":1}`,
			wantRespRaw:  `{"result":""}`,
			wantParts:    []wantMedia{{mimeType: "audio/wav", data: wavData}},
			wantNoBase64: wavData,
		},
		{
			name:        "single business object with mime_type and extra id preserves full object",
			resultJSON:  `{"type":"document","id":"doc_1","mime_type":"text/plain","data":"plain text"}`,
			wantRespRaw: `{"type":"document","id":"doc_1","mime_type":"text/plain","data":"plain text"}`,
		},
		{
			name:        "array business object with mime_type and extra id preserves full object",
			resultJSON:  `[{"type":"document","id":"doc_1","mime_type":"text/plain","data":"plain text"}]`,
			wantRespRaw: `{"result":[{"type":"document","id":"doc_1","mime_type":"text/plain","data":"plain text"}]}`,
		},
		{
			name:        "non-base64 data URL in data field is preserved rather than emitted as inlineData",
			resultJSON:  `{"type":"document","mime_type":"text/csv","data":"data:text/csv,a%2Cb"}`,
			wantRespRaw: `{"type":"document","mime_type":"text/csv","data":"data:text/csv,a%2Cb"}`,
		},
		{
			name:        "array non-base64 data URL in data field is preserved rather than emitted as inlineData",
			resultJSON:  `[{"type":"document","mime_type":"text/csv","data":"data:text/csv,a%2Cb"}]`,
			wantRespRaw: `{"result":[{"type":"document","mime_type":"text/csv","data":"data:text/csv,a%2Cb"}]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := []byte(`{
				"model": "gemini-3.5-flash",
				"input": [
					{"type": "user_input", "content": [{"type": "text", "text": "Read sample.png"}]},
					{"type": "function_call", "id": "call_1", "name": "read", "arguments": {"path": "sample.png"}},
					{"type": "function_result", "call_id": "call_1", "name": "read", "result": ` + tt.resultJSON + `}
				]
			}`)
			out, errConvert := ConvertInteractionsRequestToGemini("gemini-3.5-flash", input, false)
			if errConvert != nil {
				t.Fatalf("ConvertInteractionsRequestToGemini error = %v; output = %s", errConvert, string(out))
			}
			fr := ojson.GetBytesNoCopy(out, "contents.2.parts.0.functionResponse")
			resp := fr.Get("response")
			if !resp.Exists() || !resp.IsObject() {
				t.Fatalf("functionResponse.response = %s, want JSON object; output = %s", resp.Raw, string(out))
			}
			if resp.Raw != tt.wantRespRaw {
				t.Fatalf("functionResponse.response = %s, want %s; output = %s", resp.Raw, tt.wantRespRaw, string(out))
			}
			if tt.wantNoBase64 != "" && strings.Contains(resp.Raw, tt.wantNoBase64) {
				t.Fatalf("functionResponse.response leaked base64 payload: %s", resp.Raw)
			}

			parts := fr.Get("parts")
			if len(tt.wantParts) == 0 {
				if parts.Exists() {
					t.Fatalf("functionResponse.parts = %s, want omitted", parts.Raw)
				}
				return
			}
			gotParts := parts.Array()
			if len(gotParts) != len(tt.wantParts) {
				t.Fatalf("len(functionResponse.parts) = %d, want %d; parts = %s", len(gotParts), len(tt.wantParts), parts.Raw)
			}
			for i, want := range tt.wantParts {
				inline := gotParts[i].Get("inlineData")
				if inline.Get("mimeType").String() != want.mimeType || inline.Get("data").String() != want.data {
					t.Fatalf("functionResponse.parts[%d].inlineData = %s, want mimeType=%q data=%q", i, inline.Raw, want.mimeType, want.data)
				}
			}
		})
	}
}

func TestConvertInteractionsResponseToGeminiNonStream_FunctionResultMultimodalMedia(t *testing.T) {
	const pngData = "iVBORw0KGgo="

	for _, field := range []string{"result", "response"} {
		t.Run("multimodal_"+field, func(t *testing.T) {
			raw := []byte(`{
				"id": "i1",
				"model": "gemini-3.5-flash",
				"steps": [
					{
						"type": "function_result",
						"call_id": "call_1",
						"name": "read",
						"` + field + `": [
							{"type": "text", "text": "pic.png"},
							{"type": "image", "data": "` + pngData + `", "mime_type": "image/png"}
						]
					}
				]
			}`)
			out := ConvertInteractionsResponseToGeminiNonStream(context.Background(), "gemini-3.5-flash", nil, nil, raw, nil)
			fr := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0.functionResponse")
			if got := fr.Get("response").Raw; got != `{"result":"pic.png"}` {
				t.Fatalf("functionResponse.response = %s, want {\"result\":\"pic.png\"}; out = %s", got, string(out))
			}
			parts := fr.Get("parts").Array()
			if len(parts) != 1 {
				t.Fatalf("len(functionResponse.parts) = %d, want 1; out = %s", len(parts), string(out))
			}
			if inline := parts[0].Get("inlineData"); inline.Get("mimeType").String() != "image/png" || inline.Get("data").String() != pngData {
				t.Fatalf("functionResponse.parts[0].inlineData = %s, want image/png + %s", inline.Raw, pngData)
			}
		})
	}

	t.Run("json_object_string_still_unwrapped", func(t *testing.T) {
		raw := []byte(`{"id":"i1","model":"gemini-3.5-flash","steps":[{"type":"function_result","call_id":"call_1","name":"read","result":"{\"ok\":true}"}]}`)
		out := ConvertInteractionsResponseToGeminiNonStream(context.Background(), "gemini-3.5-flash", nil, nil, raw, nil)
		fr := ojson.GetBytesNoCopy(out, "candidates.0.content.parts.0.functionResponse")
		if got := fr.Get("response").Raw; got != `{"ok":true}` {
			t.Fatalf("functionResponse.response = %s, want {\"ok\":true}; out = %s", got, string(out))
		}
		if fr.Get("parts").Exists() {
			t.Fatalf("functionResponse.parts = %s, want omitted", fr.Get("parts").Raw)
		}
	})
}

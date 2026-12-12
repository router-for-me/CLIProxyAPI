package interactions

import (
	"errors"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
)

func TestConvertInteractionsRequestToAntigravity_FunctionResultMultimodalMedia(t *testing.T) {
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
			wantRespRaw:  `{"output":"pic.png"}`,
			wantParts:    []wantMedia{{mimeType: "image/png", data: pngData}},
			wantNoBase64: pngData,
		},
		{
			name:         "image-only array sets empty output and extracts inlineData",
			resultJSON:   `[{"type":"image","data":"` + pngData + `","mime_type":"image/png"}]`,
			wantRespRaw:  `{"output":""}`,
			wantParts:    []wantMedia{{mimeType: "image/png", data: pngData}},
			wantNoBase64: pngData,
		},
		{
			name:         "single document object extracts inlineData",
			resultJSON:   `{"type":"document","data":"` + pdfData + `","mime_type":"application/pdf"}`,
			wantRespRaw:  `{"output":""}`,
			wantParts:    []wantMedia{{mimeType: "application/pdf", data: pdfData}},
			wantNoBase64: pdfData,
		},
		{
			name:         "multiple images preserve order and join multiple text blocks",
			resultJSON:   `[{"type":"text","text":"first"},{"type":"image","data":"` + pngData + `","mime_type":"image/png"},{"type":"text","text":"second"},{"type":"image","data":"` + jpgData + `","mimeType":"image/jpeg"}]`,
			wantRespRaw:  `{"output":"first\nsecond"}`,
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
			name: "supports inline_data image_url input_audio file and data URI blocks",
			resultJSON: `[` +
				`{"inline_data":{"mime_type":"image/png","data":"` + pngData + `"}},` +
				`{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,` + jpgData + `"}},` +
				`{"type":"input_audio","input_audio":{"format":"wav","data":"` + wavData + `"}},` +
				`{"type":"file","file":{"filename":"doc.pdf","file_data":"data:application/pdf;base64,` + pdfData + `"}},` +
				`{"type":"image","uri":"data:image/png;base64,` + pngData + `"}` +
				`]`,
			wantRespRaw: `{"output":""}`,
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
			resultJSON:  `{"type":"document","data":{"title":"Spec"}}`,
			wantRespRaw: `{"type":"document","data":{"title":"Spec"}}`,
		},
		{
			name:        "structured object with business keys and no mime_type is preserved",
			resultJSON:  `{"type":"document","id":"doc_1","data":"plain text"}`,
			wantRespRaw: `{"type":"document","id":"doc_1","data":"plain text"}`,
		},
		{
			name:        "structured object with sibling keys alongside inline_data is preserved",
			resultJSON:  `{"ok":true,"inline_data":{"mime_type":"image/png","data":"` + pngData + `"}}`,
			wantRespRaw: `{"ok":true,"inline_data":{"mime_type":"image/png","data":"` + pngData + `"}}`,
		},
		{
			name:         "single audio object with sample_rate and channels extracts inlineData",
			resultJSON:   `{"type":"audio","mime_type":"audio/wav","data":"` + wavData + `","sample_rate":16000,"channels":1}`,
			wantRespRaw:  `{"output":""}`,
			wantParts:    []wantMedia{{mimeType: "audio/wav", data: wavData}},
			wantNoBase64: wavData,
		},
		{
			name:        "array business object without mime_type is not misclassified as invalid media",
			resultJSON:  `[{"type":"document","id":"doc_1","data":"plain text"}]`,
			wantRespRaw: `{"result":[{"type":"document","id":"doc_1","data":"plain text"}]}`,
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
				"model": "gemini-4-neon",
				"input": [
					{"type": "user_input", "content": [{"type": "text", "text": "Read sample.png"}]},
					{"type": "function_call", "id": "call_1", "name": "read", "arguments": {"path": "sample.png"}},
					{"type": "function_result", "call_id": "call_1", "name": "read", "result": ` + tt.resultJSON + `}
				]
			}`)
			out, errConvert := ConvertInteractionsRequestToAntigravity("gemini-4-neon", input, false)
			if errConvert != nil {
				t.Fatalf("ConvertInteractionsRequestToAntigravity error = %v; output = %s", errConvert, string(out))
			}
			fr := ojson.GetBytesNoCopy(out, "request.contents.2.parts.0.functionResponse")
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

func TestConvertInteractionsRequestToAntigravity_FunctionResultMediaMIMEValidation(t *testing.T) {
	cases := []struct {
		name       string
		resultJSON string
	}{
		{
			name:       "array image missing mime_type rejected",
			resultJSON: `[{"type":"image","data":"iVBORw0KGgo="}]`,
		},
		{
			name:       "array document octet-stream rejected",
			resultJSON: `[{"type":"document","data":"QUJD","mime_type":"application/octet-stream"}]`,
		},
		{
			name:       "image_url data URL with empty mime rejected",
			resultJSON: `[{"type":"image_url","image_url":{"url":"data:;base64,QUJD"}}]`,
		},
		{
			name:       "single image object missing mime_type rejected",
			resultJSON: `{"type":"image","data":"iVBORw0KGgo="}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := []byte(`{
				"model": "gemini-4-neon",
				"input": [
					{"type": "user_input", "content": [{"type": "text", "text": "Read file"}]},
					{"type": "function_call", "id": "call_1", "name": "read", "arguments": {}},
					{"type": "function_result", "call_id": "call_1", "name": "read", "result": ` + tc.resultJSON + `}
				]
			}`)
			body, errConvert := ConvertInteractionsRequestToAntigravity("gemini-4-neon", input, false)
			var unsupported *translatorcommon.UnsupportedPartError
			if !errors.As(errConvert, &unsupported) || unsupported.StatusCode() != 400 || !unsupported.IsRequestScoped() {
				t.Fatalf("expected 400 UnsupportedPartError, got %v; body = %s", errConvert, string(body))
			}
		})
	}
}

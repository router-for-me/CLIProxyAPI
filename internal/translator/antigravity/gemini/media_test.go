package gemini

import (
	"errors"
	"testing"

	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
)

func TestAntigravityGeminiValidatesMIMEBeforeMovingToolAttachments(t *testing.T) {
	const prefix = `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read","id":"one"}}]},{"role":"user","parts":[{"functionResponse":{"name":"read","id":"one","response":{"result":"ok"}}},{"inline_data":{"data":"JVBERi0=",`
	for _, mimeType := range []string{"", "Application/Octet-Stream; x=generic"} {
		_, err := ConvertGeminiRequestToAntigravity("gemini-3-flash", []byte(prefix+`"mime_type":"`+mimeType+`"}}]}]}`), false)
		var unsupported *translatorcommon.UnsupportedPartError
		if !errors.As(err, &unsupported) || unsupported.StatusCode() != 400 || !unsupported.IsRequestScoped() {
			t.Fatalf("MIME %q: expected request-scoped HTTP 400, got %v", mimeType, err)
		}
	}
	body, err := ConvertGeminiRequestToAntigravity("gemini-3-flash", []byte(prefix+`"mime_type":"application/pdf"}}]}]}`), false)
	if err != nil {
		t.Fatal(err)
	}
	part := ojson.GetBytesNoCopy(body, "request.contents.1.parts.0.functionResponse.parts.0.inlineData")
	if part.Get("mimeType").String() != "application/pdf" || part.Get("data").String() != "JVBERi0=" {
		t.Fatalf("the tool result PDF was not preserved: %s", body)
	}
}

func TestAntigravityGeminiRejectsNestedAndSystemOctetStream(t *testing.T) {
	for _, input := range []string{
		`{"contents":[{"parts":[{"function_response":{"parts":[{"file_data":{"mime_type":"application/octet-stream","file_uri":"gs://bucket/file"}}]}}]}]}`,
		`{"system_instruction":{"parts":[{"inlineData":{"mimeType":"application/octet-stream","data":"QUJD"}}]},"contents":[{"parts":[{"text":"hello"}]}]}`,
	} {
		if _, err := ConvertGeminiRequestToAntigravity("gemini-3-flash", []byte(input), false); err == nil {
			t.Fatalf("invalid media passed validation: %s", input)
		}
	}
}

func TestValidateAntigravityGeminiMediaIgnoresNullMediaFields(t *testing.T) {
	cases := []struct {
		name  string
		input string
	}{
		{
			name:  "null inlineData on text part",
			input: `{"contents":[{"parts":[{"text":"hello","inlineData":null}]}]}`,
		},
		{
			name:  "null inline_data on text part",
			input: `{"contents":[{"parts":[{"text":"hello","inline_data":null}]}]}`,
		},
		{
			name:  "null fileData on text part",
			input: `{"contents":[{"parts":[{"text":"hello","fileData":null}]}]}`,
		},
		{
			name:  "null file_data on text part",
			input: `{"contents":[{"parts":[{"text":"hello","file_data":null}]}]}`,
		},
		{
			name:  "null media inside functionResponse parts",
			input: `{"contents":[{"parts":[{"functionResponse":{"name":"read","response":{"result":"ok"},"parts":[{"text":"ok","inlineData":null,"fileData":null}]}}]}]}`,
		},
		{
			name:  "null systemInstruction with valid text content",
			input: `{"systemInstruction":null,"contents":[{"parts":[{"text":"hello"}]}]}`,
		},
		{
			name:  "null inlineData falls back to valid inline_data",
			input: `{"contents":[{"parts":[{"inlineData":null,"inline_data":{"mime_type":"image/png","data":"iVBORw=="}}]}]}`,
		},
		{
			name:  "null fileData falls back to valid file_data",
			input: `{"contents":[{"parts":[{"fileData":null,"file_data":{"mime_type":"application/pdf","file_uri":"gs://bucket/doc.pdf"}}]}]}`,
		},
		{
			name:  "null systemInstruction falls back to valid system_instruction",
			input: `{"systemInstruction":null,"system_instruction":{"parts":[{"inline_data":{"mime_type":"image/png","data":"iVBORw=="}}]},"contents":[{"parts":[{"text":"hello"}]}]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateAntigravityGeminiMedia(ojson.Parse(tc.input)); err != nil {
				t.Fatalf("ValidateAntigravityGeminiMedia(%s) unexpected error: %v", tc.input, err)
			}
			if _, err := ConvertGeminiRequestToAntigravity("gemini-3-flash", []byte(tc.input), false); err != nil {
				t.Fatalf("ConvertGeminiRequestToAntigravity(%s) unexpected error: %v", tc.input, err)
			}
		})
	}
}

func TestValidateAntigravityGeminiMediaNullCamelDoesNotShadowSnakeCaseValidation(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		wantType string
	}{
		{
			name:     "null inlineData falls back to invalid inline_data",
			input:    `{"contents":[{"parts":[{"inlineData":null,"inline_data":{"mime_type":"application/octet-stream","data":"QUJD"}}]}]}`,
			wantType: "attachment with an octet-stream MIME type",
		},
		{
			name:     "null fileData falls back to invalid file_data",
			input:    `{"contents":[{"parts":[{"fileData":null,"file_data":{"mime_type":"application/octet-stream","file_uri":"gs://bucket/file"}}]}]}`,
			wantType: "attachment with an octet-stream MIME type",
		},
		{
			name:     "null systemInstruction falls back to invalid system_instruction",
			input:    `{"systemInstruction":null,"system_instruction":{"parts":[{"inlineData":{"mimeType":"application/octet-stream","data":"QUJD"}}]},"contents":[{"parts":[{"text":"hello"}]}]}`,
			wantType: "attachment with an octet-stream MIME type",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateAntigravityGeminiMedia(ojson.Parse(tc.input))
			var unsupported *translatorcommon.UnsupportedPartError
			if !errors.As(err, &unsupported) || unsupported.StatusCode() != 400 || !unsupported.IsRequestScoped() || unsupported.Type != tc.wantType {
				t.Fatalf("ValidateAntigravityGeminiMedia(%s) = %v, want UnsupportedPartError{Type:%q}", tc.input, err, tc.wantType)
			}
			_, errConvert := ConvertGeminiRequestToAntigravity("gemini-3-flash", []byte(tc.input), false)
			var convertUnsupported *translatorcommon.UnsupportedPartError
			if !errors.As(errConvert, &convertUnsupported) || convertUnsupported.StatusCode() != 400 || !convertUnsupported.IsRequestScoped() || convertUnsupported.Type != tc.wantType {
				t.Fatalf("ConvertGeminiRequestToAntigravity(%s) = %v, want UnsupportedPartError{Type:%q}", tc.input, errConvert, tc.wantType)
			}
		})
	}
}

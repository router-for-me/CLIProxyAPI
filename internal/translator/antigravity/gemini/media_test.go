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

package chat_completions

import (
	"errors"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
)

const toolMediaRequestTemplate = `{"model":"m","messages":[
	{"role":"user","content":"read it"},
	{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{}"}}]},
	{"role":"tool","tool_call_id":"call_1","content":%s}
]}`

func convertToolMediaRequest(t *testing.T, modelName, toolContent string) ([]byte, error) {
	t.Helper()
	input := strings.Replace(toolMediaRequestTemplate, "%s", toolContent, 1)
	return ConvertOpenAIRequestToAntigravity(modelName, []byte(input), false)
}

func TestConvertOpenAIRequestToAntigravity_ToolImageBecomesFunctionResponsePart(t *testing.T) {
	body, errConvert := convertToolMediaRequest(t, "gemini-3-flash", `[{"type":"text","text":"a.png (image)"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]`)
	if errConvert != nil {
		t.Fatalf("convert: %v; body = %s", errConvert, body)
	}
	turnParts := ojson.GetBytesNoCopy(body, "request.contents.2.parts").Array()
	if len(turnParts) != 1 {
		t.Fatalf("expected 1 part in tool response turn (no sibling inlineData), got %d; output: %s", len(turnParts), body)
	}
	fr := turnParts[0].Get("functionResponse")
	if !fr.Exists() {
		t.Fatalf("functionResponse missing; output: %s", body)
	}
	if got := fr.Get("parts.#").Int(); got != 1 {
		t.Fatalf("functionResponse.parts count = %d, want 1; output: %s", got, body)
	}
	if got := fr.Get("parts.0.inlineData.mimeType").String(); got != "image/png" {
		t.Fatalf("inlineData.mimeType = %q, want image/png; output: %s", got, body)
	}
	if got := fr.Get("parts.0.inlineData.data").String(); got != "iVBORw0KGgo=" {
		t.Fatalf("inlineData.data = %q, want iVBORw0KGgo=; output: %s", got, body)
	}
	output := fr.Get("response.output")
	if output.Type != ojson.String || output.String() != "a.png (image)" {
		t.Fatalf("functionResponse.response.output = %s (type=%s), want %q; output: %s", output.Raw, output.Type, "a.png (image)", body)
	}
	if strings.Contains(fr.Get("response").Raw, "base64") {
		t.Fatalf("functionResponse.response must drop inline base64 payload, got %s", fr.Get("response").Raw)
	}
}

func TestConvertOpenAIRequestToAntigravity_ToolImageOnlyKeepsEmptyText(t *testing.T) {
	body, errConvert := convertToolMediaRequest(t, "gemini-3-flash", `[{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,/9j/4AAQ"}}]`)
	if errConvert != nil {
		t.Fatalf("convert: %v; body = %s", errConvert, body)
	}
	fr := ojson.GetBytesNoCopy(body, "request.contents.2.parts.0.functionResponse")
	if got := fr.Get("parts.0.inlineData.mimeType").String(); got != "image/jpeg" {
		t.Fatalf("inlineData.mimeType = %q, want image/jpeg; output: %s", got, body)
	}
	if got := fr.Get("parts.0.inlineData.data").String(); got != "/9j/4AAQ" {
		t.Fatalf("inlineData.data = %q, want /9j/4AAQ; output: %s", got, body)
	}
	output := fr.Get("response.output")
	if !output.Exists() || output.Type != ojson.String || output.String() != "" {
		t.Fatalf("functionResponse.response.output = %s (type=%s), want empty string; output: %s", output.Raw, output.Type, body)
	}
}

func TestConvertOpenAIRequestToAntigravity_ToolMultipleImagesAndMixedParts(t *testing.T) {
	toolContent := `[{"type":"text","text":"first"},{"type":"image_url","image_url":{"url":"data:image/png;charset=utf-8;base64,iVBORw0KGgo="}},{"type":"image_url","image_url":{"url":"https://example.com/remote.png"}},{"type":"text","text":"second"},{"type":"image_url","image_url":{"url":"data:image/webp;base64,UklGRg=="}}]`
	body, errConvert := convertToolMediaRequest(t, "gemini-3-flash", toolContent)
	if errConvert != nil {
		t.Fatalf("convert: %v; body = %s", errConvert, body)
	}
	fr := ojson.GetBytesNoCopy(body, "request.contents.2.parts.0.functionResponse")
	if got := fr.Get("parts.#").Int(); got != 2 {
		t.Fatalf("functionResponse.parts count = %d, want 2; output: %s", got, body)
	}
	if got := fr.Get("parts.0.inlineData.mimeType").String(); got != "image/png" {
		t.Fatalf("parts.0.inlineData.mimeType = %q, want image/png", got)
	}
	if got := fr.Get("parts.0.inlineData.data").String(); got != "iVBORw0KGgo=" {
		t.Fatalf("parts.0.inlineData.data = %q, want iVBORw0KGgo=", got)
	}
	if got := fr.Get("parts.1.inlineData.mimeType").String(); got != "image/webp" {
		t.Fatalf("parts.1.inlineData.mimeType = %q, want image/webp", got)
	}
	if got := fr.Get("parts.1.inlineData.data").String(); got != "UklGRg==" {
		t.Fatalf("parts.1.inlineData.data = %q, want UklGRg==", got)
	}
	wantOutput := "first\n{\"type\":\"image_url\",\"image_url\":{\"url\":\"https://example.com/remote.png\"}}\nsecond"
	if got := fr.Get("response.output").String(); got != wantOutput {
		t.Fatalf("functionResponse.response.output = %q, want %q", got, wantOutput)
	}
}

func TestConvertOpenAIRequestToAntigravity_ToolContentWithoutInlineImageStaysText(t *testing.T) {
	cases := map[string]struct {
		content    string
		wantOutput string
	}{
		"string": {
			content:    `"plain output"`,
			wantOutput: "plain output",
		},
		"text array": {
			content:    `[{"type":"text","text":"one"},{"type":"text","text":"two"}]`,
			wantOutput: `[{"type":"text","text":"one"},{"type":"text","text":"two"}]`,
		},
		"remote image url": {
			content:    `[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]`,
			wantOutput: `[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]`,
		},
		"empty base64 data url": {
			content:    `[{"type":"image_url","image_url":{"url":"data:image/png;base64,"}}]`,
			wantOutput: `[{"type":"image_url","image_url":{"url":"data:image/png;base64,"}}]`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			body, errConvert := convertToolMediaRequest(t, "gemini-3-flash", tc.content)
			if errConvert != nil {
				t.Fatalf("convert: %v; body = %s", errConvert, body)
			}
			fr := ojson.GetBytesNoCopy(body, "request.contents.2.parts.0.functionResponse")
			if fr.Get("parts").Exists() {
				t.Fatalf("unexpected functionResponse.parts; output: %s", body)
			}
			if got := fr.Get("response.output").String(); got != tc.wantOutput {
				t.Fatalf("functionResponse.response.output = %q, want %q; output: %s", got, tc.wantOutput, body)
			}
		})
	}
}

func TestConvertOpenAIRequestToAntigravity_ToolImageRejectsInvalidMIME(t *testing.T) {
	for _, dataURL := range []string{
		"data:;base64,QUJD",
		"data:Application/Octet-Stream;base64,QUJD",
		"data:invalid;base64,QUJD",
	} {
		t.Run(dataURL, func(t *testing.T) {
			_, errConvert := convertToolMediaRequest(t, "gemini-3-flash", `[{"type":"text","text":"file"},{"type":"image_url","image_url":{"url":"`+dataURL+`"}}]`)
			var unsupported *translatorcommon.UnsupportedPartError
			if !errors.As(errConvert, &unsupported) || unsupported.StatusCode() != 400 || !unsupported.IsRequestScoped() || !strings.Contains(unsupported.Error(), "MIME") {
				t.Fatalf("expected request-scoped HTTP 400 MIME error, got %v", errConvert)
			}
		})
	}
}

func TestConvertOpenAIRequestToAntigravity_ToolImagePreservedForClaudeModel(t *testing.T) {
	body, errConvert := convertToolMediaRequest(t, "claude-sonnet-4-6", `[{"type":"text","text":"pic.png"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]`)
	if errConvert != nil {
		t.Fatalf("convert: %v; body = %s", errConvert, body)
	}
	fr := ojson.GetBytesNoCopy(body, "request.contents.2.parts.0.functionResponse")
	if got := fr.Get("parts.0.inlineData.mimeType").String(); got != "image/png" {
		t.Fatalf("inlineData.mimeType = %q, want image/png; output: %s", got, body)
	}
	if got := fr.Get("parts.0.inlineData.data").String(); got != "iVBORw0KGgo=" {
		t.Fatalf("inlineData.data = %q, want iVBORw0KGgo=; output: %s", got, body)
	}
	if got := fr.Get("response.output").String(); got != "pic.png" {
		t.Fatalf("functionResponse.response.output = %q, want pic.png; output: %s", got, body)
	}
}

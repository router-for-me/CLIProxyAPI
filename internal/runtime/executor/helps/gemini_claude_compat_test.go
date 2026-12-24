package helps

import (
	"context"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestTranslateRequestWithAPIKeyModelCompatibility_GeminiToClaude(t *testing.T) {
	sig := base64.StdEncoding.EncodeToString([]byte{0x86, 0xed, 0x36, 0x63, 0xcf, 0x6c, 0xe2, 0x03})
	payload := []byte(`{
		"contents":[
			{"role":"user","parts":[{"text":"Weather in Tokyo?"}]},
			{"role":"model","parts":[
				{"thought":true,"text":"Checking","thoughtSignature":"` + sig + `"},
				{"thoughtSignature":"` + sig + `","functionCall":{"id":"call_1","name":"get_weather","args":{"city":"Tokyo"}}}
			]},
			{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"get_weather","response":{"result":"18C"}}}]}
		]
	}`)

	compatBody, errCompat := TranslateRequestReturningError(
		context.Background(),
		nil,
		nil,
		sdktranslator.FormatGemini,
		sdktranslator.FormatClaude,
		"gemini-4-neon-cc-format",
		payload,
		true,
		true,
	)
	if errCompat != nil {
		t.Fatalf("compat TranslateRequestReturningError failed: %v", errCompat)
	}
	compatBlocks := ojson.GetBytesNoCopy(compatBody, "messages.1.content").Array()
	if len(compatBlocks) != 2 || compatBlocks[0].Get("type").String() != "thinking" || compatBlocks[0].Get("signature").String() != sig {
		t.Fatalf("compat assistant blocks = %s, want [thinking(sig), tool_use]", ojson.GetBytesNoCopy(compatBody, "messages.1.content").Raw)
	}

	defaultBody, errDefault := TranslateRequestReturningError(
		context.Background(),
		nil,
		nil,
		sdktranslator.FormatGemini,
		sdktranslator.FormatClaude,
		"gemini-4-neon-cc-format",
		payload,
		true,
		false,
	)
	if errDefault != nil {
		t.Fatalf("default TranslateRequestReturningError failed: %v", errDefault)
	}
	defaultBlocks := ojson.GetBytesNoCopy(defaultBody, "messages.1.content").Array()
	if len(defaultBlocks) != 1 || defaultBlocks[0].Get("type").String() != "tool_use" {
		t.Fatalf("default assistant blocks = %s, want [tool_use]", ojson.GetBytesNoCopy(defaultBody, "messages.1.content").Raw)
	}
}

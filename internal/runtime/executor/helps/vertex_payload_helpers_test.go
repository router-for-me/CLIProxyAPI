package helps

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestVertexStreamFunctionCallArgumentsFormats(t *testing.T) {
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"stream_function_call_arguments": "true"}}
	const input = `{"tools":[{"function_declarations":[{"name":"lookup"}]}],"tool_config":{"function_calling_config":{"mode":"ANY","allowed_function_names":["lookup"]}}}`
	for _, format := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatClaude, sdktranslator.FormatInteractions} {
		doc := ojson.NewDocString(input)
		EnableVertexStreamingArgumentsDoc(doc, auth, format)
		if doc.String() != input {
			t.Errorf("unexpected change for %s", format)
		}
	}
	doc := ojson.NewDocString(input)
	EnableVertexStreamingArgumentsDoc(doc, auth, sdktranslator.FormatGemini)
	fc := doc.Get("tool_config.function_calling_config")
	if doc.Get("toolConfig").Exists() || doc.Get("tool_config.functionCallingConfig").Exists() || !fc.Get("stream_function_call_arguments").Bool() || fc.Get("mode").String() != "ANY" || fc.Get("allowed_function_names.0").String() != "lookup" {
		t.Fatalf("unexpected tool config: %s", doc.String())
	}
}

func TestStripVertexToolCallIDsReusesPayloadWithoutIDs(t *testing.T) {
	input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"lookup","args":{"id":9007199254740993}}}]}]}`)
	for _, format := range []string{"openai-response", "openai"} {
		output := StripVertexOpenAIResponsesToolCallIDs(input, format)
		if &output[0] != &input[0] {
			t.Fatalf("payload without tool call IDs was copied for format %q", format)
		}
	}
}

func TestStripVertexToolCallIDsRebuildsContentsOnce(t *testing.T) {
	input := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"lookup","args":{"id":9007199254740993}}}]},{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"lookup","response":{"id":"keep"}}}]}]}`)
	for _, format := range []string{"openai-response", "openai", " OpenAI "} {
		t.Run(format, func(t *testing.T) {
			output := StripVertexOpenAIResponsesToolCallIDs(input, format)
			if ojson.GetBytes(output, "contents.0.parts.0.functionCall.id").Exists() {
				t.Fatal("functionCall.id was not removed")
			}
			if ojson.GetBytes(output, "contents.1.parts.0.functionResponse.id").Exists() {
				t.Fatal("functionResponse.id was not removed")
			}
			if got := ojson.GetBytes(output, "contents.1.parts.0.functionResponse.response.id").String(); got != "keep" {
				t.Fatalf("nested response id = %q, want keep", got)
			}
			if got := ojson.GetBytes(output, "contents.0.parts.0.functionCall.args.id").Raw; got != "9007199254740993" {
				t.Fatalf("large integer = %s, want exact original value", got)
			}
		})
	}
	t.Run("preserves_non_openai_source_format", func(t *testing.T) {
		output := StripVertexOpenAIResponsesToolCallIDs(input, "gemini")
		if &output[0] != &input[0] {
			t.Fatal("non-OpenAI payload should be reused unchanged")
		}
		if got := ojson.GetBytes(output, "contents.0.parts.0.functionCall.id").String(); got != "call_1" {
			t.Fatalf("functionCall.id = %q, want call_1", got)
		}
	})
}

var benchmarkVertexPayloadOutput []byte

func BenchmarkStripVertexToolCallIDsLargeNoopPayload(b *testing.B) {
	input := []byte(`{"contents":[{"role":"user","parts":[{"text":"` + strings.Repeat("x", 8<<20) + `"}]}]}`)
	b.ReportAllocs()
	b.SetBytes(int64(len(input)))
	b.ResetTimer()
	for b.Loop() {
		benchmarkVertexPayloadOutput = StripVertexOpenAIResponsesToolCallIDs(input, "openai-response")
	}
}

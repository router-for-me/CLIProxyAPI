package helps

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// EnableVertexStreamingArgumentsDoc opts in only for native Gemini and Responses.
// Other translators cannot yet track overlapping partial calls for one candidate.
func EnableVertexStreamingArgumentsDoc(doc *ojson.Doc, auth *cliproxyauth.Auth, format sdktranslator.Format) {
	if auth == nil || doc == nil {
		return
	}
	enabled, _ := auth.Metadata["stream_function_call_arguments"].(bool)
	if !enabled && auth.Attributes["stream_function_call_arguments"] != "true" {
		return
	}
	if format != sdktranslator.FormatOpenAIResponse && format != sdktranslator.FormatGemini {
		return
	}
	for _, tool := range doc.Get("tools").Array() {
		if tool.Get("functionDeclarations.0").Exists() || tool.Get("function_declarations.0").Exists() {
			// Native requests may already use protobuf field names at either level.
			root := "toolConfig"
			if doc.Get("tool_config").Exists() {
				root = "tool_config"
			}
			path := root + ".functionCallingConfig"
			if doc.Get(root + ".function_calling_config").Exists() {
				path = root + ".function_calling_config"
			}
			field := ".streamFunctionCallArguments"
			if doc.Get(path+".stream_function_call_arguments").Exists() || (strings.HasSuffix(path, ".function_calling_config") && !doc.Get(path+field).Exists()) {
				field = ".stream_function_call_arguments"
			}
			_ = doc.Set(path+field, true)
			return
		}
	}
}

func shouldStripVertexToolCallIDs(sourceFormat string) bool {
	trimmed := strings.TrimSpace(sourceFormat)
	return strings.EqualFold(trimmed, "openai-response") || strings.EqualFold(trimmed, "openai")
}

// StripVertexOpenAIResponsesToolCallIDs removes OpenAI Responses and OpenAI Chat
// Completions call IDs that Vertex rejects in Gemini functionCall/functionResponse payloads.
func StripVertexOpenAIResponsesToolCallIDs(payload []byte, sourceFormat string) []byte {
	if len(payload) == 0 || !shouldStripVertexToolCallIDs(sourceFormat) {
		return payload
	}
	doc := ojson.NewDoc(payload)
	if !StripVertexOpenAIResponsesToolCallIDsDoc(doc, sourceFormat) {
		return payload
	}
	return doc.Bytes()
}

// StripVertexOpenAIResponsesToolCallIDsDoc removes OpenAI Responses and OpenAI Chat
// Completions call IDs that Vertex rejects in Gemini functionCall/functionResponse
// payloads in place on doc.
func StripVertexOpenAIResponsesToolCallIDsDoc(doc *ojson.Doc, sourceFormat string) bool {
	if doc == nil || doc.Len() == 0 || !shouldStripVertexToolCallIDs(sourceFormat) {
		return false
	}

	contents := doc.Get("contents")
	if !contents.IsArray() {
		return false
	}

	changed := false
	for cIdx, content := range contents.Array() {
		parts := content.Get("parts")
		if !parts.IsArray() {
			continue
		}
		for pIdx, part := range parts.Array() {
			for _, field := range []string{"functionCall.id", "functionResponse.id"} {
				if !part.Get(field).Exists() {
					continue
				}
				if errDel := doc.Delete(fmt.Sprintf("contents.%d.parts.%d.%s", cIdx, pIdx, field)); errDel == nil {
					changed = true
				}
			}
		}
	}
	return changed
}

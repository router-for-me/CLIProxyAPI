package helps

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/tiktoken-go/tokenizer"
)

// TokenizerForModel returns a tokenizer codec suitable for an OpenAI-style model id.
func TokenizerForModel(model string) (tokenizer.Codec, error) {
	sanitized := strings.ToLower(strings.TrimSpace(model))
	switch {
	case sanitized == "":
		return tokenizer.Get(tokenizer.Cl100kBase)
	case strings.HasPrefix(sanitized, "gpt-5"):
		return tokenizer.ForModel(tokenizer.GPT5)
	case strings.HasPrefix(sanitized, "gpt-5.1"):
		return tokenizer.ForModel(tokenizer.GPT5)
	case strings.HasPrefix(sanitized, "gpt-4.1"):
		return tokenizer.ForModel(tokenizer.GPT41)
	case strings.HasPrefix(sanitized, "gpt-4o"):
		return tokenizer.ForModel(tokenizer.GPT4o)
	case strings.HasPrefix(sanitized, "gpt-4"):
		return tokenizer.ForModel(tokenizer.GPT4)
	case strings.HasPrefix(sanitized, "gpt-3.5"), strings.HasPrefix(sanitized, "gpt-3"):
		return tokenizer.ForModel(tokenizer.GPT35Turbo)
	case strings.HasPrefix(sanitized, "o1"):
		return tokenizer.ForModel(tokenizer.O1)
	case strings.HasPrefix(sanitized, "o3"):
		return tokenizer.ForModel(tokenizer.O3)
	case strings.HasPrefix(sanitized, "o4"):
		return tokenizer.ForModel(tokenizer.O4Mini)
	default:
		return tokenizer.Get(tokenizer.O200kBase)
	}
}

// CountOpenAIChatTokens approximates prompt tokens for OpenAI chat completions payloads.
func CountOpenAIChatTokens(enc tokenizer.Codec, payload []byte) (int64, error) {
	if enc == nil {
		return 0, fmt.Errorf("encoder is nil")
	}
	if len(payload) == 0 {
		return 0, nil
	}

	root := util.ParseGJSONBytesNoCopy(payload)
	segments := make([]string, 0, 32)

	collectOpenAIMessages(root.Get("messages"), &segments)
	collectOpenAITools(root.Get("tools"), &segments)
	collectOpenAIFunctions(root.Get("functions"), &segments)
	collectOpenAIToolChoice(root.Get("tool_choice"), &segments)
	collectOpenAIResponseFormat(root.Get("response_format"), &segments)
	addIfNotEmpty(&segments, root.Get("input").String())
	addIfNotEmpty(&segments, root.Get("prompt").String())

	joined := strings.TrimSpace(strings.Join(segments, "\n"))
	if joined == "" {
		return 0, nil
	}

	count, err := enc.Count(joined)
	if err != nil {
		return 0, err
	}
	return int64(count), nil
}

// CountGeminiContentTokens approximates prompt tokens for Gemini generateContent payloads.
func CountGeminiContentTokens(enc tokenizer.Codec, payload []byte) (int64, error) {
	if enc == nil {
		return 0, fmt.Errorf("encoder is nil")
	}
	if len(payload) == 0 {
		return 0, nil
	}

	root := util.ParseGJSONBytesNoCopy(payload)
	segments := make([]string, 0, 32)
	collectGeminiContents(root.Get("contents"), &segments)
	collectGeminiSystemInstruction(root, &segments)
	collectGeminiTools(root.Get("tools"), &segments)
	if toolConfig := root.Get("toolConfig"); toolConfig.Exists() {
		addIfNotEmpty(&segments, toolConfig.Raw)
	} else if toolConfig := root.Get("tool_config"); toolConfig.Exists() {
		addIfNotEmpty(&segments, toolConfig.Raw)
	}
	joined := strings.TrimSpace(strings.Join(segments, "\n"))
	if joined == "" {
		return 0, nil
	}
	count, err := enc.Count(joined)
	if err != nil {
		return 0, err
	}
	return int64(count), nil
}

func collectGeminiContents(contents ojson.Result, segments *[]string) {
	if !contents.Exists() || !contents.IsArray() {
		return
	}
	contents.ForEach(func(_, content ojson.Result) bool {
		addIfNotEmpty(segments, content.Get("role").String())
		collectGeminiParts(content.Get("parts"), segments)
		return true
	})
}

func collectGeminiSystemInstruction(root ojson.Result, segments *[]string) {
	node := root.Get("systemInstruction")
	if !node.Exists() {
		node = root.Get("system_instruction")
	}
	if !node.Exists() {
		return
	}
	if parts := node.Get("parts"); parts.Exists() && parts.IsArray() {
		collectGeminiParts(parts, segments)
		return
	}
	if node.Type == ojson.String {
		addIfNotEmpty(segments, node.String())
		return
	}
	addIfNotEmpty(segments, node.Raw)
}

func collectGeminiParts(parts ojson.Result, segments *[]string) {
	if !parts.Exists() || !parts.IsArray() {
		return
	}
	parts.ForEach(func(_, part ojson.Result) bool {
		addIfNotEmpty(segments, part.Get("text").String())
		if fc := part.Get("functionCall"); fc.Exists() {
			addIfNotEmpty(segments, fc.Get("name").String())
			if args := fc.Get("args"); args.Exists() {
				addIfNotEmpty(segments, args.Raw)
			}
		}
		if fc := part.Get("function_call"); fc.Exists() {
			addIfNotEmpty(segments, fc.Get("name").String())
			if args := fc.Get("args"); args.Exists() {
				addIfNotEmpty(segments, args.Raw)
			}
		}
		if fr := part.Get("functionResponse"); fr.Exists() {
			addIfNotEmpty(segments, fr.Get("name").String())
			if response := fr.Get("response"); response.Exists() {
				addIfNotEmpty(segments, response.Raw)
			}
		}
		if fr := part.Get("function_response"); fr.Exists() {
			addIfNotEmpty(segments, fr.Get("name").String())
			if response := fr.Get("response"); response.Exists() {
				addIfNotEmpty(segments, response.Raw)
			}
		}
		if inline := part.Get("inlineData"); inline.Exists() {
			addIfNotEmpty(segments, inline.Get("mimeType").String())
			addIfNotEmpty(segments, inline.Get("data").String())
		}
		if inline := part.Get("inline_data"); inline.Exists() {
			addIfNotEmpty(segments, inline.Get("mime_type").String())
			addIfNotEmpty(segments, inline.Get("data").String())
		}
		if file := part.Get("fileData"); file.Exists() {
			addIfNotEmpty(segments, file.Get("mimeType").String())
			addIfNotEmpty(segments, file.Get("fileUri").String())
		}
		if file := part.Get("file_data"); file.Exists() {
			addIfNotEmpty(segments, file.Get("mime_type").String())
			addIfNotEmpty(segments, file.Get("file_uri").String())
		}
		if code := part.Get("executableCode"); code.Exists() {
			addIfNotEmpty(segments, code.Get("code").String())
		}
		if code := part.Get("executable_code"); code.Exists() {
			addIfNotEmpty(segments, code.Get("code").String())
		}
		if result := part.Get("codeExecutionResult"); result.Exists() {
			addIfNotEmpty(segments, result.Get("output").String())
		}
		if result := part.Get("code_execution_result"); result.Exists() {
			addIfNotEmpty(segments, result.Get("output").String())
		}
		return true
	})
}

func collectGeminiTools(tools ojson.Result, segments *[]string) {
	if !tools.Exists() || !tools.IsArray() {
		return
	}
	tools.ForEach(func(_, tool ojson.Result) bool {
		declarations := tool.Get("functionDeclarations")
		if !declarations.Exists() {
			declarations = tool.Get("function_declarations")
		}
		if declarations.Exists() && declarations.IsArray() {
			declarations.ForEach(func(_, declaration ojson.Result) bool {
				addIfNotEmpty(segments, declaration.Get("name").String())
				addIfNotEmpty(segments, declaration.Get("description").String())
				if params := declaration.Get("parameters"); params.Exists() {
					addIfNotEmpty(segments, params.Raw)
				} else if params := declaration.Get("parametersJsonSchema"); params.Exists() {
					addIfNotEmpty(segments, params.Raw)
				} else if params := declaration.Get("parameters_json_schema"); params.Exists() {
					addIfNotEmpty(segments, params.Raw)
				}
				return true
			})
			return true
		}
		addIfNotEmpty(segments, tool.Raw)
		return true
	})
}

// BuildOpenAIUsageJSON returns a minimal usage structure understood by downstream translators.
func BuildOpenAIUsageJSON(count int64) []byte {
	return []byte(fmt.Sprintf(`{"usage":{"prompt_tokens":%d,"completion_tokens":0,"total_tokens":%d}}`, count, count))
}

func collectOpenAIMessages(messages ojson.Result, segments *[]string) {
	if !messages.Exists() || !messages.IsArray() {
		return
	}
	messages.ForEach(func(_, message ojson.Result) bool {
		addIfNotEmpty(segments, message.Get("role").String())
		addIfNotEmpty(segments, message.Get("name").String())
		collectOpenAIContent(message.Get("content"), segments)
		collectOpenAIToolCalls(message.Get("tool_calls"), segments)
		collectOpenAIFunctionCall(message.Get("function_call"), segments)
		return true
	})
}

func collectOpenAIContent(content ojson.Result, segments *[]string) {
	if !content.Exists() {
		return
	}
	if content.Type == ojson.String {
		addIfNotEmpty(segments, content.String())
		return
	}
	if content.IsArray() {
		content.ForEach(func(_, part ojson.Result) bool {
			partType := part.Get("type").String()
			switch partType {
			case "text", "input_text", "output_text":
				addIfNotEmpty(segments, part.Get("text").String())
			case "image_url":
				addIfNotEmpty(segments, part.Get("image_url.url").String())
			case "input_audio", "output_audio", "audio":
				addIfNotEmpty(segments, part.Get("id").String())
			case "tool_result":
				addIfNotEmpty(segments, part.Get("name").String())
				collectOpenAIContent(part.Get("content"), segments)
			default:
				if part.IsArray() {
					collectOpenAIContent(part, segments)
					return true
				}
				if part.Type == ojson.JSON {
					addIfNotEmpty(segments, part.Raw)
					return true
				}
				addIfNotEmpty(segments, part.String())
			}
			return true
		})
		return
	}
	if content.Type == ojson.JSON {
		addIfNotEmpty(segments, content.Raw)
	}
}

func collectOpenAIToolCalls(calls ojson.Result, segments *[]string) {
	if !calls.Exists() || !calls.IsArray() {
		return
	}
	calls.ForEach(func(_, call ojson.Result) bool {
		addIfNotEmpty(segments, call.Get("id").String())
		addIfNotEmpty(segments, call.Get("type").String())
		function := call.Get("function")
		if function.Exists() {
			addIfNotEmpty(segments, function.Get("name").String())
			addIfNotEmpty(segments, function.Get("description").String())
			addIfNotEmpty(segments, function.Get("arguments").String())
			if params := function.Get("parameters"); params.Exists() {
				addIfNotEmpty(segments, params.Raw)
			}
		}
		return true
	})
}

func collectOpenAIFunctionCall(call ojson.Result, segments *[]string) {
	if !call.Exists() {
		return
	}
	addIfNotEmpty(segments, call.Get("name").String())
	addIfNotEmpty(segments, call.Get("arguments").String())
}

func collectOpenAITools(tools ojson.Result, segments *[]string) {
	if !tools.Exists() {
		return
	}
	if tools.IsArray() {
		tools.ForEach(func(_, tool ojson.Result) bool {
			appendToolPayload(tool, segments)
			return true
		})
		return
	}
	appendToolPayload(tools, segments)
}

func collectOpenAIFunctions(functions ojson.Result, segments *[]string) {
	if !functions.Exists() || !functions.IsArray() {
		return
	}
	functions.ForEach(func(_, function ojson.Result) bool {
		addIfNotEmpty(segments, function.Get("name").String())
		addIfNotEmpty(segments, function.Get("description").String())
		if params := function.Get("parameters"); params.Exists() {
			addIfNotEmpty(segments, params.Raw)
		}
		return true
	})
}

func collectOpenAIToolChoice(choice ojson.Result, segments *[]string) {
	if !choice.Exists() {
		return
	}
	if choice.Type == ojson.String {
		addIfNotEmpty(segments, choice.String())
		return
	}
	addIfNotEmpty(segments, choice.Raw)
}

func collectOpenAIResponseFormat(format ojson.Result, segments *[]string) {
	if !format.Exists() {
		return
	}
	addIfNotEmpty(segments, format.Get("type").String())
	addIfNotEmpty(segments, format.Get("name").String())
	if schema := format.Get("json_schema"); schema.Exists() {
		addIfNotEmpty(segments, schema.Raw)
	}
	if schema := format.Get("schema"); schema.Exists() {
		addIfNotEmpty(segments, schema.Raw)
	}
}

func appendToolPayload(tool ojson.Result, segments *[]string) {
	if !tool.Exists() {
		return
	}
	addIfNotEmpty(segments, tool.Get("type").String())
	addIfNotEmpty(segments, tool.Get("name").String())
	addIfNotEmpty(segments, tool.Get("description").String())
	if function := tool.Get("function"); function.Exists() {
		addIfNotEmpty(segments, function.Get("name").String())
		addIfNotEmpty(segments, function.Get("description").String())
		if params := function.Get("parameters"); params.Exists() {
			addIfNotEmpty(segments, params.Raw)
		}
	}
}

func addIfNotEmpty(segments *[]string, value string) {
	if segments == nil {
		return
	}
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		*segments = append(*segments, trimmed)
	}
}

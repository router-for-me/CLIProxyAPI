package helps

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func parseShortModelVersionToken(token string) int {
	// Snapshot dates (8+ digits such as 20250929) are not major/minor version numbers.
	if token == "" || len(token) >= 8 {
		return -1
	}
	for i := 0; i < len(token); i++ {
		if token[i] < '0' || token[i] > '9' {
			return -1
		}
	}
	v, err := strconv.Atoi(token)
	if err != nil {
		return -1
	}
	return v
}

// ClaudeModelRejectsAssistantPrefill reports whether a Claude model family
// disallows trailing assistant message prefill upstream (Fable, Claude 4.6+,
// and Claude 5+).
func ClaudeModelRejectsAssistantPrefill(modelName string) bool {
	normalized := strings.ToLower(strings.TrimSpace(thinking.ParseSuffix(strings.TrimSpace(modelName)).ModelName))
	if normalized == "" {
		return false
	}
	if idx := strings.LastIndexByte(normalized, '/'); idx >= 0 {
		normalized = normalized[idx+1:]
	}
	if idx := strings.IndexByte(normalized, '['); idx >= 0 {
		normalized = normalized[:idx]
	}
	if idx := strings.IndexByte(normalized, '@'); idx >= 0 {
		normalized = normalized[:idx]
	}
	normalized = strings.TrimPrefix(normalized, "claude-")
	normalized = strings.TrimSuffix(normalized, "-thinking")
	tokens := strings.Split(strings.ReplaceAll(normalized, ".", "-"), "-")
	if len(tokens) == 0 {
		return false
	}
	if tokens[0] == "fable" {
		return true
	}
	if len(tokens) < 2 || (tokens[0] != "opus" && tokens[0] != "sonnet" && tokens[0] != "haiku") {
		return false
	}
	major := parseShortModelVersionToken(tokens[1])
	if major >= 5 {
		return true
	}
	return major == 4 && len(tokens) > 2 && parseShortModelVersionToken(tokens[2]) >= 6
}

// GeminiModelSupportsAssistantPrefill reports whether a direct Gemini API /
// Vertex / AI Studio model supports ending contents on a model text turn for
// continuation. Upstream Gemini API added HTTP 400 prefilled model turn
// validation starting with Gemini 3.5 Flash-Lite, Gemini 3.6 Flash, and all
// subsequent Gemini 3.x / 4+ / Helium releases.
func GeminiModelSupportsAssistantPrefill(modelName string) bool {
	normalized := strings.ToLower(strings.TrimSpace(thinking.ParseSuffix(strings.TrimSpace(modelName)).ModelName))
	if normalized == "" {
		return false
	}
	if idx := strings.LastIndexByte(normalized, '/'); idx >= 0 {
		normalized = normalized[idx+1:]
	}
	if idx := strings.IndexByte(normalized, '@'); idx >= 0 {
		normalized = normalized[:idx]
	}
	if strings.Contains(normalized, "image") ||
		strings.Contains(normalized, "imagen") ||
		strings.Contains(normalized, "helium") ||
		strings.Contains(normalized, "transcribe") ||
		strings.Contains(normalized, "tts") ||
		strings.Contains(normalized, "embedding") {
		return false
	}
	normalized = strings.ReplaceAll(normalized, "gemini-for-google-", "gemini-")
	normalized = strings.ReplaceAll(normalized, "2p5", "2.5")
	rest, ok := strings.CutPrefix(normalized, "gemini-")
	if !ok || rest == "" {
		return false
	}
	tokens := strings.Split(strings.ReplaceAll(rest, ".", "-"), "-")
	if len(tokens) == 0 {
		return false
	}
	major := parseShortModelVersionToken(tokens[0])
	switch {
	case major >= 4:
		return false
	case major == 3:
		minor := 0
		if len(tokens) > 1 {
			if m := parseShortModelVersionToken(tokens[1]); m >= 0 {
				minor = m
			}
		}
		if minor >= 6 {
			return false
		}
		if minor == 5 && strings.Contains(rest, "lite") {
			return false
		}
		return true
	case major >= 1 && major <= 2:
		return true
	default:
		return false
	}
}

// AntigravityModelSupportsAssistantPrefill reports whether an Antigravity Cloud
// Code OAuth target model supports trailing model/assistant text prefill.
// Verified against live v1internal endpoints: Cloud Code rejects trailing model
// turns on standard conversational gemini-* models, while allowing prefill on
// tab completion, paper-volcano EAP, flash-image / nano-banana, pre-4.6 Claude,
// and OpenAI-Vertex models.
func AntigravityModelSupportsAssistantPrefill(modelName string) bool {
	base := strings.ToLower(strings.TrimSpace(thinking.ParseSuffix(strings.TrimSpace(modelName)).ModelName))
	if base == "" {
		return false
	}
	if idx := strings.LastIndexByte(base, '/'); idx >= 0 {
		base = base[idx+1:]
	}
	if strings.HasPrefix(base, "tab_") ||
		strings.HasPrefix(base, "tab-") ||
		strings.HasPrefix(base, "paper-volcano") ||
		base == "gemini-3.1-flash-image" ||
		strings.HasPrefix(base, "gemini-nano-banana") {
		return true
	}
	if strings.Contains(base, "image") || strings.Contains(base, "imagen") {
		return false
	}
	if IsAntigravityAnthropicModel(base) {
		return !ClaudeModelRejectsAssistantPrefill(base)
	}
	if strings.HasPrefix(base, "gpt-oss") || strings.HasPrefix(base, "glm-") {
		return true
	}
	return false
}

// ExtractOpenAIChatAssistantPrefillPrefix inspects an OpenAI Chat Completions
// request body and returns the trailing assistant message text when the final
// message carries "role":"assistant" and explicit "prefix":true without tool calls.
func ExtractOpenAIChatAssistantPrefillPrefix(rawJSON []byte) (string, bool) {
	if len(rawJSON) == 0 {
		return "", false
	}
	messages := ojson.GetBytesNoCopy(rawJSON, "messages")
	if !messages.IsArray() {
		return "", false
	}
	arr := messages.Array()
	if len(arr) == 0 {
		return "", false
	}
	last := arr[len(arr)-1]
	if !strings.EqualFold(strings.TrimSpace(last.Get("role").String()), "assistant") {
		return "", false
	}
	if last.Get("prefix").Type != ojson.True {
		return "", false
	}
	if tcs := last.Get("tool_calls"); tcs.IsArray() && len(tcs.Array()) > 0 {
		return "", false
	}

	content := last.Get("content")
	switch {
	case content.Type == ojson.String:
		text := content.String()
		if text == "" {
			return "", false
		}
		return strings.Clone(text), true
	case content.IsArray():
		var sb strings.Builder
		for _, item := range content.Array() {
			if item.Get("type").String() == "text" {
				sb.WriteString(item.Get("text").String())
			}
		}
		if sb.Len() == 0 {
			return "", false
		}
		return sb.String(), true
	default:
		return "", false
	}
}

// EnsureOpenAIChatPrefillPrefix prepends an explicit Chat Completions assistant
// prefill prefix ("prefix": true) to each choice's message.content in a
// non-streaming OpenAI Chat Completions response.
func EnsureOpenAIChatPrefillPrefix(originalRequestRawJSON, responseJSON []byte) []byte {
	prefix, ok := ExtractOpenAIChatAssistantPrefillPrefix(originalRequestRawJSON)
	if !ok || prefix == "" || len(responseJSON) == 0 {
		return responseJSON
	}
	choices := ojson.GetBytesNoCopy(responseJSON, "choices")
	if !choices.IsArray() {
		return responseJSON
	}
	choiceArr := choices.Array()
	if len(choiceArr) == 0 {
		return responseJSON
	}
	doc := ojson.NewDoc(responseJSON)
	changed := false
	for i, choice := range choiceArr {
		if !choice.Get("message").IsObject() {
			continue
		}
		existing := ""
		if cur := choice.Get("message.content"); cur.Type == ojson.String {
			existing = cur.String()
		}
		if doc.Set(fmt.Sprintf("choices.%d.message.content", i), prefix+existing) == nil {
			changed = true
		}
	}
	if !changed {
		return responseJSON
	}
	return doc.Bytes()
}

// OpenAIChatPrefillStreamStitcher prepends an explicit OpenAI Chat Completions
// assistant prefill prefix ("prefix": true) once onto the first streamed text
// delta chunk.
type OpenAIChatPrefillStreamStitcher struct {
	prefix      string
	emitted     bool
	sawToolCall bool
}

// NewOpenAIChatPrefillStreamStitcher returns a stream stitcher when
// responseFormat is OpenAI Chat Completions and originalRequestRawJSON ends
// with an assistant message marked "prefix": true, or nil otherwise.
func NewOpenAIChatPrefillStreamStitcher(responseFormat sdktranslator.Format, originalRequestRawJSON []byte) *OpenAIChatPrefillStreamStitcher {
	if responseFormat != sdktranslator.FormatOpenAI {
		return nil
	}
	prefix, ok := ExtractOpenAIChatAssistantPrefillPrefix(originalRequestRawJSON)
	if !ok || prefix == "" {
		return nil
	}
	return &OpenAIChatPrefillStreamStitcher{prefix: prefix}
}

// Reset restores pre-emission state when an upstream stream leg retries before
// emitting chunks to the downstream client.
func (s *OpenAIChatPrefillStreamStitcher) Reset() {
	if s == nil {
		return
	}
	s.emitted = false
	s.sawToolCall = false
}

// Apply mutates or inserts a chunk so the prefill prefix is emitted once ahead
// of the model's continuation tokens.
func (s *OpenAIChatPrefillStreamStitcher) Apply(chunks [][]byte) [][]byte {
	if s == nil || s.emitted || s.prefix == "" || len(chunks) == 0 {
		return chunks
	}
	out := make([][]byte, 0, len(chunks)+1)
	for i, chunk := range chunks {
		if s.emitted || len(chunk) == 0 {
			out = append(out, chunk)
			continue
		}
		trimmed := bytes.TrimSpace(chunk)
		hasSSEPrefix := false
		jsonSlice := trimmed
		if bytes.HasPrefix(trimmed, []byte("data:")) {
			hasSSEPrefix = true
			jsonSlice = bytes.TrimSpace(trimmed[5:])
		}
		if len(jsonSlice) == 0 || bytes.Equal(jsonSlice, []byte("[DONE]")) || !ojson.ValidBytes(jsonSlice) {
			out = append(out, chunk)
			continue
		}
		if tcs := ojson.GetBytesNoCopy(jsonSlice, "choices.0.delta.tool_calls"); tcs.IsArray() && len(tcs.Array()) > 0 {
			s.sawToolCall = true
			out = append(out, chunk)
			continue
		}
		content := ojson.GetBytesNoCopy(jsonSlice, "choices.0.delta.content")
		if content.Type == ojson.String {
			doc := ojson.NewDoc(jsonSlice)
			if doc.Set("choices.0.delta.content", s.prefix+content.String()) == nil {
				s.emitted = true
				rewritten := doc.Bytes()
				if hasSSEPrefix {
					rewritten = append(append([]byte("data: "), rewritten...), '\n', '\n')
				}
				out = append(out, rewritten)
				out = append(out, chunks[i+1:]...)
				return out
			}
		}
		finishReason := ojson.GetBytesNoCopy(jsonSlice, "choices.0.finish_reason")
		if !s.sawToolCall && finishReason.Type == ojson.String && finishReason.String() != "" {
			prefixDoc := ojson.NewDoc(jsonSlice)
			_ = prefixDoc.SetRaw("choices.0.finish_reason", "null")
			if prefixDoc.Get("choices.0.native_finish_reason").Exists() {
				_ = prefixDoc.SetRaw("choices.0.native_finish_reason", "null")
			}
			_ = prefixDoc.Delete("usage")
			_ = prefixDoc.Set("choices.0.delta.role", "assistant")
			_ = prefixDoc.Set("choices.0.delta.content", s.prefix)
			s.emitted = true
			prefixBytes := prefixDoc.Bytes()
			if hasSSEPrefix {
				prefixBytes = append(append([]byte("data: "), prefixBytes...), '\n', '\n')
			}
			out = append(out, prefixBytes, chunk)
			out = append(out, chunks[i+1:]...)
			return out
		}
		out = append(out, chunk)
	}
	return out
}

// HasGeminiAssistantTextPrefillTailDoc reports whether the contents array at path
// has at least two turns and ends with a model/assistant turn carrying non-empty
// visible text without tool calls or tool responses.
func HasGeminiAssistantTextPrefillTailDoc(doc *ojson.Doc, path string) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	contents := doc.Get(path)
	if !contents.IsArray() {
		return false
	}
	arr := contents.Array()
	if len(arr) < 2 {
		return false
	}
	last := arr[len(arr)-1]
	role := strings.ToLower(strings.TrimSpace(last.Get("role").String()))
	if role != "model" && role != "assistant" {
		return false
	}
	parts := last.Get("parts")
	if !parts.IsArray() {
		return false
	}
	hasVisibleText := false
	for _, part := range parts.Array() {
		if part.Get("functionCall").Exists() || part.Get("function_call").Exists() ||
			part.Get("functionResponse").Exists() || part.Get("function_response").Exists() ||
			part.Get("toolCall").Exists() || part.Get("tool_call").Exists() ||
			part.Get("toolResponse").Exists() || part.Get("tool_response").Exists() {
			return false
		}
		if !part.Get("thought").Bool() {
			if txt := part.Get("text"); txt.Type == ojson.String && txt.String() != "" {
				hasVisibleText = true
			}
		}
	}
	return hasVisibleText
}

// EnsureGeminiPrefillAwareBoundaryUserContentDoc drops trailing thought-only
// model turns, ensures a leading user turn, and appends a trailing empty user
// turn unless allowPrefill is true and the request ends on a valid text prefill turn.
func EnsureGeminiPrefillAwareBoundaryUserContentDoc(doc *ojson.Doc, path string, allowPrefill bool) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	changed := DropGeminiTrailingThoughtOnlyContentDoc(doc, path)
	if EnsureGeminiLeadingUserContentDoc(doc, path) {
		changed = true
	}
	if allowPrefill && HasGeminiAssistantTextPrefillTailDoc(doc, path) {
		return changed
	}
	if EnsureGeminiTrailingUserContentDoc(doc, path) {
		changed = true
	}
	return changed
}

func geminiFinalModelTurnStartsWithSignedThought(doc *ojson.Doc, path string) bool {
	contents := doc.Get(path)
	if !contents.IsArray() {
		return false
	}
	arr := contents.Array()
	if len(arr) == 0 {
		return false
	}
	parts := arr[len(arr)-1].Get("parts")
	if !parts.IsArray() {
		return false
	}
	partArr := parts.Array()
	if len(partArr) == 0 || !partArr[0].Get("thought").Bool() {
		return false
	}
	if sig := strings.TrimSpace(partArr[0].Get("thoughtSignature").String()); sig != "" {
		return true
	}
	return strings.TrimSpace(partArr[0].Get("thought_signature").String()) != ""
}

// StripAntigravityThinkingForUnsignedClaudePrefillDoc removes built-in thinkingConfig
// before FinalizePayloadDoc when a prefill-capable Antigravity Claude request ends
// on an unsigned model text prefill turn. Upstream Anthropic rejects thinking mode
// unless a final assistant message begins with a signed thinking block.
func StripAntigravityThinkingForUnsignedClaudePrefillDoc(modelName string, doc *ojson.Doc) bool {
	if doc == nil || !IsAntigravityAnthropicModel(modelName) || ClaudeModelRejectsAssistantPrefill(modelName) {
		return false
	}
	if !HasGeminiAssistantTextPrefillTailDoc(doc, "request.contents") {
		return false
	}
	if geminiFinalModelTurnStartsWithSignedThought(doc, "request.contents") {
		return false
	}
	changed := false
	for _, path := range []string{
		"request.generationConfig.thinkingConfig",
		"request.generationConfig.thinking_config",
		"request.generation_config.thinkingConfig",
		"request.generation_config.thinking_config",
	} {
		if doc.Get(path).Exists() && doc.Delete(path) == nil {
			changed = true
		}
	}
	if gcSnake := doc.Get("request.generation_config"); gcSnake.Exists() && gcSnake.IsObject() && len(gcSnake.Map()) == 0 {
		_ = doc.Delete("request.generation_config")
	}
	return changed
}

// HasUnsignedClaudeAssistantTextPrefillTailDoc reports whether a Claude /v1/messages
// document has at least two messages and ends on an assistant text prefill turn
// that does not begin with a thinking or redacted_thinking block.
func HasUnsignedClaudeAssistantTextPrefillTailDoc(doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	messages := doc.Get("messages")
	if !messages.IsArray() {
		return false
	}
	arr := messages.Array()
	if len(arr) < 2 {
		return false
	}
	last := arr[len(arr)-1]
	if !strings.EqualFold(strings.TrimSpace(last.Get("role").String()), "assistant") {
		return false
	}
	content := last.Get("content")
	if content.Type == ojson.String {
		return content.String() != ""
	}
	if !content.IsArray() {
		return false
	}
	blocks := content.Array()
	if len(blocks) == 0 {
		return false
	}
	firstType := strings.ToLower(strings.TrimSpace(blocks[0].Get("type").String()))
	if firstType == "thinking" || firstType == "redacted_thinking" {
		return false
	}
	hasText := false
	for _, block := range blocks {
		switch strings.ToLower(strings.TrimSpace(block.Get("type").String())) {
		case "tool_use", "server_tool_use", "web_search_tool_result":
			return false
		case "text":
			if block.Get("text").String() != "" {
				hasText = true
			}
		}
	}
	return hasText
}

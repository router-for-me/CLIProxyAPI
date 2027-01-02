// Package openai provides response translation functionality for Claude Code to OpenAI API compatibility.
// This package handles the conversion of Claude Code API responses into OpenAI Chat Completions-compatible
// JSON format, transforming streaming events and non-streaming responses into the format
// expected by OpenAI API clients. It supports both streaming and non-streaming modes,
// handling text content, tool calls, reasoning content, and usage metadata appropriately.
package chat_completions

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

var (
	dataTag = []byte("data:")
)

// ConvertAnthropicResponseToOpenAIParams holds parameters for response conversion
type ConvertAnthropicResponseToOpenAIParams struct {
	CreatedAt         int64
	ResponseID        string
	Model             string
	Fallbacks         translatorcommon.ClaudeFallbackChain
	FinishReason      string
	Usage             claudeUsageTokens
	TrailingUsageSent bool
	// Tool calls accumulator for streaming
	ToolCallsAccumulator map[int]*ToolCallAccumulator
	NextToolCallIndex    int
	ToolNameMap          map[string]string
	ToolNameMapResolved  bool
}

type claudeUsageTokens struct {
	InputTokens              int64
	OutputTokens             int64
	CacheCreationInputTokens int64
	CacheReadInputTokens     int64
	ThinkingTokens           int64
	HasThinkingTokens        bool
	HasUsage                 bool
}

// ToolCallAccumulator holds per-tool-call state. The streaming path tracks
// whether any arguments delta has been emitted; the non-streaming path buffers Arguments.
type ToolCallAccumulator struct {
	ID               string
	Name             string
	Index            int
	InitialArguments string
	Arguments        strings.Builder
	ArgumentsEmitted bool
}

func claudeInitialToolUseArguments(contentBlock ojson.Result) string {
	input := contentBlock.Get("input")
	if !input.Exists() || !input.IsObject() {
		return ""
	}
	raw := strings.TrimSpace(input.Raw)
	if raw == "" || raw == "{}" {
		return ""
	}
	return strings.Clone(raw)
}

func (u *claudeUsageTokens) Merge(usage ojson.Result) {
	if !usage.Exists() {
		return
	}
	u.HasUsage = true
	if inputTokens := usage.Get("input_tokens"); inputTokens.Exists() {
		u.InputTokens = inputTokens.Int()
	}
	if outputTokens := usage.Get("output_tokens"); outputTokens.Exists() {
		u.OutputTokens = outputTokens.Int()
	}
	if cacheCreationInputTokens := usage.Get("cache_creation_input_tokens"); cacheCreationInputTokens.Exists() {
		u.CacheCreationInputTokens = cacheCreationInputTokens.Int()
	}
	if cacheReadInputTokens := usage.Get("cache_read_input_tokens"); cacheReadInputTokens.Exists() {
		u.CacheReadInputTokens = cacheReadInputTokens.Int()
	}
	if thinkingTokens := usage.Get("output_tokens_details.thinking_tokens"); thinkingTokens.Exists() {
		u.ThinkingTokens = thinkingTokens.Int()
		u.HasThinkingTokens = true
	}
}

// applyReasoningTokensDoc maps Claude's output_tokens_details.thinking_tokens to OpenAI's
// completion_tokens_details.reasoning_tokens. Both are a subset of the output token count.
// The field is left out when upstream did not report it, so clients never see a false 0.
func (u claudeUsageTokens) applyReasoningTokensDoc(outDoc *ojson.Doc) {
	if !u.HasThinkingTokens {
		return
	}
	_ = outDoc.Set("usage.completion_tokens_details.reasoning_tokens", u.ThinkingTokens)
}

func (u claudeUsageTokens) OpenAIUsage() (promptTokens, completionTokens, totalTokens, cachedTokens, cachedCreationTokens int64) {
	cachedTokens = u.CacheReadInputTokens
	cachedCreationTokens = u.CacheCreationInputTokens
	promptTokens = u.InputTokens + cachedCreationTokens + cachedTokens
	completionTokens = u.OutputTokens
	totalTokens = promptTokens + completionTokens
	return promptTokens, completionTokens, totalTokens, cachedTokens, cachedCreationTokens
}

func effectiveChatResponseModel(servedModel, requestedModel string) string {
	if servedModel != "" {
		return servedModel
	}
	return requestedModel
}

func buildClaudeOpenAIToolNameRestoreMap(originalRequestRawJSON []byte) map[string]string {
	if len(originalRequestRawJSON) == 0 {
		return nil
	}
	tools := util.ParseGJSONBytesNoCopy(originalRequestRawJSON).Get("tools")
	if !tools.IsArray() {
		return nil
	}
	var restore map[string]string
	tools.ForEach(func(_, tool ojson.Result) bool {
		if tool.Get("type").String() != "function" {
			return true
		}
		orig := tool.Get("function.name").String()
		if orig == "" {
			return true
		}
		sanitized := util.SanitizeClaudeFunctionName(orig)
		if restore == nil {
			restore = make(map[string]string)
		}
		if _, exists := restore[sanitized]; !exists {
			restore[strings.Clone(sanitized)] = strings.Clone(orig)
		}
		return true
	})
	return restore
}

func restoreClaudeOpenAIToolName(name string, restoreMap map[string]string) string {
	if orig, ok := restoreMap[name]; ok && orig != "" {
		return orig
	}
	return name
}

func formatClaudeErrorToOpenAI(root ojson.Result) ([]byte, bool) {
	errorData := root.Get("error")
	if !errorData.Exists() {
		return nil, false
	}
	errorDoc := ojson.NewDoc([]byte(`{"error":{"message":"","type":""}}`))
	_ = errorDoc.Set("error.message", errorData.Get("message").String())
	_ = errorDoc.Set("error.type", errorData.Get("type").String())
	return errorDoc.Bytes(), true
}

// ConvertClaudeResponseToOpenAI converts Claude Code streaming response format to OpenAI Chat Completions format.
// This function processes various Claude Code event types and transforms them into OpenAI-compatible JSON responses.
// It handles text content, tool calls, reasoning content, and usage metadata, outputting responses that match
// the OpenAI API format. The function supports incremental updates for streaming responses.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response
//   - rawJSON: The raw JSON response from the Claude Code API
//   - param: A pointer to a parameter object for maintaining state between calls
//
// Returns:
//   - [][]byte: A slice of OpenAI-compatible JSON responses
func ConvertClaudeResponseToOpenAI(_ context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	if *param == nil {
		*param = &ConvertAnthropicResponseToOpenAIParams{
			CreatedAt:    0,
			ResponseID:   "",
			FinishReason: "",
		}
	}

	if !bytes.HasPrefix(rawJSON, dataTag) {
		return [][]byte{}
	}
	rawJSON = bytes.TrimSpace(rawJSON[5:])

	root := util.ParseGJSONBytesNoCopy(rawJSON)
	eventType := root.Get("type").String()

	// Base OpenAI streaming response template
	templateDoc := ojson.NewDoc([]byte(`{"id":"","object":"chat.completion.chunk","created":0,"model":"","choices":[{"index":0,"delta":{},"finish_reason":null}]}`))

	p := (*param).(*ConvertAnthropicResponseToOpenAIParams)

	// Set model (prefer authoritative upstream serving model when known)
	if chunkModel := effectiveChatResponseModel(p.Model, modelName); chunkModel != "" {
		_ = templateDoc.Set("model", chunkModel)
	}

	// Set response ID and creation time
	if p.ResponseID != "" {
		_ = templateDoc.Set("id", p.ResponseID)
	}
	if p.CreatedAt > 0 {
		_ = templateDoc.Set("created", p.CreatedAt)
	}

	switch eventType {
	case "message_start":
		// Initialize response with message metadata when a new message begins
		if message := root.Get("message"); message.Exists() {
			p.ResponseID = strings.Clone(message.Get("id").String())
			p.CreatedAt = time.Now().Unix()
			p.Fallbacks.Reset()
			upstreamModel := strings.TrimSpace(message.Get("model").String())
			if upstreamModel != "" {
				p.Model = strings.Clone(upstreamModel)
			}

			_ = templateDoc.Set("id", p.ResponseID)
			if chunkModel := effectiveChatResponseModel(p.Model, modelName); chunkModel != "" {
				_ = templateDoc.Set("model", chunkModel)
			}
			_ = templateDoc.Set("created", p.CreatedAt)

			// Set initial role to assistant for the response
			_ = templateDoc.Set("choices.0.delta.role", "assistant")
			if fromModel, toModel, ok := translatorcommon.ClaudePreTokenFallbackModels(originalRequestRawJSON, requestRawJSON, modelName, upstreamModel); ok {
				if fbBytes := p.Fallbacks.RecordPreToken(fromModel, toModel, "", nil); len(fbBytes) > 0 {
					_ = templateDoc.SetRawBytes("choices.0.delta.fallback", fbBytes)
				}
			}

			// Initialize tool calls accumulator for tracking tool call progress
			if p.ToolCallsAccumulator == nil {
				p.ToolCallsAccumulator = make(map[int]*ToolCallAccumulator)
			}
			p.NextToolCallIndex = 0
			p.Usage.Merge(message.Get("usage"))
		}
		return [][]byte{templateDoc.Bytes()}

	case "content_block_start":
		// Start of a content block (text, tool use, fallback boundary, or reasoning)
		if contentBlock := root.Get("content_block"); contentBlock.Exists() {
			blockType := contentBlock.Get("type").String()

			if blockType == "text" {
				if initText := contentBlock.Get("text").String(); initText != "" {
					_ = templateDoc.Set("choices.0.delta.content", initText)
					return [][]byte{templateDoc.Bytes()}
				}
				return [][]byte{}
			}

			if blockType == "fallback" {
				toModel := strings.TrimSpace(contentBlock.Get("to.model").String())
				fromModel := strings.TrimSpace(contentBlock.Get("from.model").String())
				if toModel != "" {
					p.Model = strings.Clone(toModel)
					_ = templateDoc.Set("model", p.Model)
				}
				fbBytes := p.Fallbacks.RecordBlock(
					contentBlock,
					effectiveChatResponseModel(fromModel, modelName),
					effectiveChatResponseModel(toModel, p.Model),
					"",
					nil,
				)
				if len(fbBytes) > 0 {
					_ = templateDoc.SetRawBytes("choices.0.delta.fallback", fbBytes)
					if allBytes := p.Fallbacks.ArrayBytes(); len(allBytes) > 0 {
						_ = templateDoc.SetRawBytes("choices.0.delta.fallbacks", allBytes)
					}
					return [][]byte{templateDoc.Bytes()}
				}
				if toModel != "" {
					return [][]byte{templateDoc.Bytes()}
				}
				return [][]byte{}
			}

			if blockType == "tool_use" {
				// Start of tool call - initialize accumulator to track arguments
				if !p.ToolNameMapResolved {
					p.ToolNameMap = buildClaudeOpenAIToolNameRestoreMap(originalRequestRawJSON)
					p.ToolNameMapResolved = true
				}
				toolCallID := strings.Clone(contentBlock.Get("id").String())
				toolName := strings.Clone(restoreClaudeOpenAIToolName(contentBlock.Get("name").String(), p.ToolNameMap))
				index := int(root.Get("index").Int())

				if p.ToolCallsAccumulator == nil {
					p.ToolCallsAccumulator = make(map[int]*ToolCallAccumulator)
				}

				toolCallIndex := p.NextToolCallIndex
				p.NextToolCallIndex++

				p.ToolCallsAccumulator[index] = &ToolCallAccumulator{
					ID:               toolCallID,
					Name:             toolName,
					Index:            toolCallIndex,
					InitialArguments: claudeInitialToolUseArguments(contentBlock),
				}

				// Emit the opening tool call chunk immediately with empty arguments so
				// subsequent input_json_delta events can stream incrementally.
				_ = templateDoc.Set("choices.0.delta.tool_calls.0.index", toolCallIndex)
				_ = templateDoc.Set("choices.0.delta.tool_calls.0.id", toolCallID)
				_ = templateDoc.Set("choices.0.delta.tool_calls.0.type", "function")
				_ = templateDoc.Set("choices.0.delta.tool_calls.0.function.name", toolName)
				_ = templateDoc.Set("choices.0.delta.tool_calls.0.function.arguments", "")
				return [][]byte{templateDoc.Bytes()}
			}
		}
		return [][]byte{}

	case "content_block_delta":
		// Handle content delta (text, tool use arguments, or reasoning content)
		hasContent := false
		if delta := root.Get("delta"); delta.Exists() {
			deltaType := delta.Get("type").String()

			switch deltaType {
			case "text_delta":
				// Text content delta - send incremental text updates
				if text := delta.Get("text"); text.Exists() {
					_ = templateDoc.Set("choices.0.delta.content", text.String())
					hasContent = true
				}
			case "thinking_delta":
				// Accumulate reasoning/thinking content
				if thinking := delta.Get("thinking"); thinking.Exists() {
					_ = templateDoc.Set("choices.0.delta.reasoning_content", thinking.String())
					hasContent = true
				}
			case "input_json_delta":
				// Tool use input delta - forward each non-empty fragment as an OpenAI arguments delta
				partialJSON := delta.Get("partial_json").String()
				if partialJSON == "" || p.ToolCallsAccumulator == nil {
					return [][]byte{}
				}
				index := int(root.Get("index").Int())
				accumulator, exists := p.ToolCallsAccumulator[index]
				if !exists {
					return [][]byte{}
				}
				accumulator.ArgumentsEmitted = true
				_ = templateDoc.Set("choices.0.delta.tool_calls.0.index", accumulator.Index)
				_ = templateDoc.Set("choices.0.delta.tool_calls.0.function.arguments", partialJSON)
				return [][]byte{templateDoc.Bytes()}
			}
		}
		if hasContent {
			return [][]byte{templateDoc.Bytes()}
		} else {
			return [][]byte{}
		}

	case "content_block_stop":
		// End of content block - emit "{}" for a tool call that streamed no arguments
		index := int(root.Get("index").Int())
		if p.ToolCallsAccumulator != nil {
			if accumulator, exists := p.ToolCallsAccumulator[index]; exists {
				delete(p.ToolCallsAccumulator, index)
				if !accumulator.ArgumentsEmitted {
					fallbackArgs := "{}"
					if accumulator.InitialArguments != "" {
						fallbackArgs = accumulator.InitialArguments
					}
					_ = templateDoc.Set("choices.0.delta.tool_calls.0.index", accumulator.Index)
					_ = templateDoc.Set("choices.0.delta.tool_calls.0.function.arguments", fallbackArgs)
					return [][]byte{templateDoc.Bytes()}
				}
			}
		}
		return [][]byte{}

	case "message_delta":
		// Handle message-level changes including stop reason and usage
		if delta := root.Get("delta"); delta.Exists() {
			if stopReason := delta.Get("stop_reason"); stopReason.Exists() {
				(*param).(*ConvertAnthropicResponseToOpenAIParams).FinishReason = mapAnthropicStopReasonToOpenAI(stopReason.String())
				_ = templateDoc.Set("choices.0.finish_reason", (*param).(*ConvertAnthropicResponseToOpenAIParams).FinishReason)
			}
		}

		// Handle usage information for token counts
		if usage := root.Get("usage"); usage.Exists() {
			if iterModel, newHops := p.Fallbacks.RecordIterations(usage.Get("iterations"), modelName, "", nil); iterModel != "" {
				p.Model = iterModel
				_ = templateDoc.Set("model", p.Model)
				if len(newHops) > 0 {
					_ = templateDoc.SetRawBytes("choices.0.delta.fallback", p.Fallbacks.Latest())
					if allBytes := p.Fallbacks.ArrayBytes(); len(allBytes) > 0 {
						_ = templateDoc.SetRawBytes("choices.0.delta.fallbacks", allBytes)
					}
				}
			}
			p.Usage.Merge(usage)
			promptTokens, completionTokens, totalTokens, cachedTokens, cachedCreationTokens := p.Usage.OpenAIUsage()
			_ = templateDoc.Set("usage.prompt_tokens", promptTokens)
			_ = templateDoc.Set("usage.completion_tokens", completionTokens)
			_ = templateDoc.Set("usage.total_tokens", totalTokens)
			_ = templateDoc.Set("usage.prompt_tokens_details.cached_tokens", cachedTokens)
			_ = templateDoc.Set("usage.prompt_tokens_details.cached_creation_tokens", cachedCreationTokens)
			_ = templateDoc.Set("usage.prompt_tokens_details.cache_write_tokens", cachedCreationTokens)
			p.Usage.applyReasoningTokensDoc(templateDoc)
		}
		return [][]byte{templateDoc.Bytes()}

	case "message_stop":
		// Final message event - emit standard OpenAI trailing usage chunk with empty choices array if usage was tracked.
		if p.Usage.HasUsage && !p.TrailingUsageSent {
			p.TrailingUsageSent = true
			usageDoc := ojson.NewDoc([]byte(`{"id":"","object":"chat.completion.chunk","created":0,"model":"","choices":[]}`))
			if p.ResponseID != "" {
				_ = usageDoc.Set("id", p.ResponseID)
			}
			if chunkModel := effectiveChatResponseModel(p.Model, modelName); chunkModel != "" {
				_ = usageDoc.Set("model", chunkModel)
			}
			if p.CreatedAt > 0 {
				_ = usageDoc.Set("created", p.CreatedAt)
			}
			promptTokens, completionTokens, totalTokens, cachedTokens, cachedCreationTokens := p.Usage.OpenAIUsage()
			_ = usageDoc.Set("usage.prompt_tokens", promptTokens)
			_ = usageDoc.Set("usage.completion_tokens", completionTokens)
			_ = usageDoc.Set("usage.total_tokens", totalTokens)
			_ = usageDoc.Set("usage.prompt_tokens_details.cached_tokens", cachedTokens)
			_ = usageDoc.Set("usage.prompt_tokens_details.cached_creation_tokens", cachedCreationTokens)
			_ = usageDoc.Set("usage.prompt_tokens_details.cache_write_tokens", cachedCreationTokens)
			p.Usage.applyReasoningTokensDoc(usageDoc)
			return [][]byte{usageDoc.Bytes()}
		}
		return [][]byte{}

	case "ping":
		// Ping events for keeping connection alive - no output needed
		return [][]byte{}

	case "error":
		// Error event - format and return error response
		if errBytes, ok := formatClaudeErrorToOpenAI(root); ok {
			return [][]byte{errBytes}
		}
		return [][]byte{}

	default:
		// Unknown event type - ignore
		return [][]byte{}
	}
}

// mapAnthropicStopReasonToOpenAI maps Anthropic stop reasons to OpenAI stop reasons
func mapAnthropicStopReasonToOpenAI(anthropicReason string) string {
	switch anthropicReason {
	case "end_turn":
		return "stop"
	case "tool_use":
		return "tool_calls"
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "stop_sequence":
		return "stop"
	case "refusal", "sensitive":
		return "content_filter"
	default:
		return "stop"
	}
}

// ConvertClaudeResponseToOpenAINonStream converts a non-streaming Claude Code response to a non-streaming OpenAI response.
// This function processes the complete Claude Code response and transforms it into a single OpenAI-compatible
// JSON response. It handles message content, tool calls, reasoning content, and usage metadata, combining all
// the information into a single response that matches the OpenAI API format.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response (unused in current implementation)
//   - rawJSON: The raw JSON response from the Claude Code API
//   - param: A pointer to a parameter object for the conversion (unused in current implementation)
//
// Returns:
//   - []byte: An OpenAI-compatible JSON response containing all message content and metadata
func ConvertClaudeResponseToOpenAINonStream(_ context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, _ *any) []byte {
	rawJSON, _ = translatorcommon.ClaudeMessagesJSONToSSE(rawJSON)
	chunks := make([][]byte, 0)

	lines := bytes.Split(rawJSON, []byte("\n"))
	for _, line := range lines {
		if !bytes.HasPrefix(line, dataTag) {
			continue
		}
		chunks = append(chunks, bytes.TrimSpace(line[5:]))
	}

	if len(chunks) == 0 && ojson.ValidBytes(rawJSON) {
		root := util.ParseGJSONBytesNoCopy(rawJSON)
		if root.Get("type").String() == "error" {
			if errBytes, ok := formatClaudeErrorToOpenAI(root); ok {
				return errBytes
			}
		}
	}

	// Base OpenAI non-streaming response template
	outDoc := ojson.NewDoc([]byte(`{"id":"","object":"chat.completion","created":0,"model":"","choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`))

	var messageID string
	var model string
	var createdAt int64
	var stopReason string
	var contentParts []string
	var reasoningParts []string
	var fallbacks translatorcommon.ClaudeFallbackChain
	currentContentLen := 0
	usageTokens := claudeUsageTokens{}
	toolCallsAccumulator := make(map[int]*ToolCallAccumulator)

	for _, chunk := range chunks {
		root := util.ParseGJSONBytesNoCopy(chunk)
		eventType := root.Get("type").String()

		switch eventType {
		case "message_start":
			// Extract initial message metadata including ID, model, and input token count
			if message := root.Get("message"); message.Exists() {
				messageID = message.Get("id").String()
				if m := strings.TrimSpace(message.Get("model").String()); m != "" {
					model = m
				}
				if fromModel, toModel, ok := translatorcommon.ClaudePreTokenFallbackModels(originalRequestRawJSON, requestRawJSON, modelName, model); ok {
					offset := 0
					fallbacks.RecordPreToken(fromModel, toModel, "content_offset", &offset)
				}
				createdAt = time.Now().Unix()
				usageTokens.Merge(message.Get("usage"))
			}

		case "content_block_start":
			// Handle different content block types at the beginning
			if contentBlock := root.Get("content_block"); contentBlock.Exists() {
				blockType := contentBlock.Get("type").String()
				if blockType == "thinking" {
					// Start of thinking/reasoning content - skip for now as it's handled in delta
					continue
				} else if blockType == "text" {
					if initText := contentBlock.Get("text").String(); initText != "" {
						contentParts = append(contentParts, initText)
						currentContentLen += len(initText)
					}
				} else if blockType == "fallback" {
					toModel := strings.TrimSpace(contentBlock.Get("to.model").String())
					fromModel := strings.TrimSpace(contentBlock.Get("from.model").String())
					if toModel != "" {
						model = toModel
					}
					offset := currentContentLen
					fallbacks.RecordBlock(
						contentBlock,
						effectiveChatResponseModel(fromModel, modelName),
						effectiveChatResponseModel(toModel, model),
						"content_offset",
						&offset,
					)
				} else if blockType == "tool_use" {
					// Initialize tool call accumulator for this index
					index := int(root.Get("index").Int())
					toolCallsAccumulator[index] = &ToolCallAccumulator{
						ID:               contentBlock.Get("id").String(),
						Name:             contentBlock.Get("name").String(),
						InitialArguments: claudeInitialToolUseArguments(contentBlock),
					}
				}
			}

		case "content_block_delta":
			// Process incremental content updates
			if delta := root.Get("delta"); delta.Exists() {
				deltaType := delta.Get("type").String()
				switch deltaType {
				case "text_delta":
					// Accumulate text content
					if text := delta.Get("text"); text.Exists() {
						textStr := text.String()
						contentParts = append(contentParts, textStr)
						currentContentLen += len(textStr)
					}
				case "thinking_delta":
					// Accumulate reasoning/thinking content
					if thinking := delta.Get("thinking"); thinking.Exists() {
						reasoningParts = append(reasoningParts, thinking.String())
					}
				case "input_json_delta":
					// Accumulate tool call arguments
					if partialJSON := delta.Get("partial_json"); partialJSON.Exists() {
						index := int(root.Get("index").Int())
						if accumulator, exists := toolCallsAccumulator[index]; exists {
							accumulator.Arguments.WriteString(partialJSON.String())
						}
					}
				}
			}

		case "content_block_stop":
			// Finalize tool call arguments for this index when content block ends
			index := int(root.Get("index").Int())
			if accumulator, exists := toolCallsAccumulator[index]; exists {
				if accumulator.Arguments.Len() == 0 {
					if accumulator.InitialArguments != "" {
						accumulator.Arguments.WriteString(accumulator.InitialArguments)
					} else {
						accumulator.Arguments.WriteString("{}")
					}
				}
			}

		case "message_delta":
			// Extract stop reason and output token count when message ends
			if delta := root.Get("delta"); delta.Exists() {
				if sr := delta.Get("stop_reason"); sr.Exists() {
					stopReason = sr.String()
				}
			}
			if usage := root.Get("usage"); usage.Exists() {
				offset := 0
				if iterModel, _ := fallbacks.RecordIterations(usage.Get("iterations"), modelName, "content_offset", &offset); iterModel != "" {
					model = iterModel
				}
				usageTokens.Merge(usage)
			}

		case "error":
			if errBytes, ok := formatClaudeErrorToOpenAI(root); ok {
				return errBytes
			}
		}
	}

	if usageTokens.HasUsage {
		promptTokens, completionTokens, totalTokens, cachedTokens, cachedCreationTokens := usageTokens.OpenAIUsage()
		_ = outDoc.Set("usage.prompt_tokens", promptTokens)
		_ = outDoc.Set("usage.completion_tokens", completionTokens)
		_ = outDoc.Set("usage.total_tokens", totalTokens)
		_ = outDoc.Set("usage.prompt_tokens_details.cached_tokens", cachedTokens)
		_ = outDoc.Set("usage.prompt_tokens_details.cached_creation_tokens", cachedCreationTokens)
		_ = outDoc.Set("usage.prompt_tokens_details.cache_write_tokens", cachedCreationTokens)
		usageTokens.applyReasoningTokensDoc(outDoc)
	}

	// Set basic response fields including message ID, creation time, and model
	_ = outDoc.Set("id", messageID)
	_ = outDoc.Set("created", createdAt)
	_ = outDoc.Set("model", effectiveChatResponseModel(model, modelName))

	// Set message content by combining all text parts
	messageContent := strings.Join(contentParts, "")
	_ = outDoc.Set("choices.0.message.content", messageContent)
	if latestFB := fallbacks.Latest(); len(latestFB) > 0 {
		_ = outDoc.SetRawBytes("choices.0.message.fallback", latestFB)
		_ = outDoc.SetRawBytes("choices.0.message.fallbacks", fallbacks.ArrayBytes())
	}

	// Add reasoning content if available (following OpenAI reasoning format)
	if len(reasoningParts) > 0 {
		reasoningContent := strings.Join(reasoningParts, "")
		// Add reasoning as a separate field in the message
		_ = outDoc.Set("choices.0.message.reasoning_content", reasoningContent)
	}

	// Set tool calls if any were accumulated during processing
	if len(toolCallsAccumulator) > 0 {
		toolNameMap := buildClaudeOpenAIToolNameRestoreMap(originalRequestRawJSON)
		toolCallsCount := 0
		maxIndex := -1
		for index := range toolCallsAccumulator {
			if index > maxIndex {
				maxIndex = index
			}
		}

		for i := 0; i <= maxIndex; i++ {
			accumulator, exists := toolCallsAccumulator[i]
			if !exists {
				continue
			}

			arguments := accumulator.Arguments.String()

			idPath := fmt.Sprintf("choices.0.message.tool_calls.%d.id", toolCallsCount)
			typePath := fmt.Sprintf("choices.0.message.tool_calls.%d.type", toolCallsCount)
			namePath := fmt.Sprintf("choices.0.message.tool_calls.%d.function.name", toolCallsCount)
			argumentsPath := fmt.Sprintf("choices.0.message.tool_calls.%d.function.arguments", toolCallsCount)

			_ = outDoc.Set(idPath, accumulator.ID)
			_ = outDoc.Set(typePath, "function")
			_ = outDoc.Set(namePath, restoreClaudeOpenAIToolName(accumulator.Name, toolNameMap))
			_ = outDoc.Set(argumentsPath, arguments)
			toolCallsCount++
		}
		if finishReason := mapAnthropicStopReasonToOpenAI(stopReason); toolCallsCount > 0 && finishReason != "length" {
			_ = outDoc.Set("choices.0.finish_reason", "tool_calls")
		} else if finishReason != "stop" {
			_ = outDoc.Set("choices.0.finish_reason", finishReason)
		}
	} else if finishReason := mapAnthropicStopReasonToOpenAI(stopReason); finishReason != "stop" {
		_ = outDoc.Set("choices.0.finish_reason", finishReason)
	}

	return outDoc.Bytes()
}

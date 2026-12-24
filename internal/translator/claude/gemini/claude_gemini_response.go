// Package gemini provides response translation functionality for Claude Code to Gemini API compatibility.
// This package handles the conversion of Claude Code API responses into Gemini-compatible
// JSON format, transforming streaming events and non-streaming responses into the format
// expected by Gemini API clients. It supports both streaming and non-streaming modes,
// handling text content, tool calls, and usage metadata appropriately.
package gemini

import (
	"bytes"
	"context"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

var (
	dataTag = []byte("data:")
)

type compatThoughtSignatureContextKey struct{}

const claudeGeminiCompatSignatureCarrierPrefix = "cpa-claude-gemini-sig-v1:"

// WithCompatThoughtSignature enables compatibility-mode thoughtSignature
// preservation for Claude-to-Gemini response translation.
func WithCompatThoughtSignature(ctx context.Context, enabled bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, compatThoughtSignatureContextKey{}, enabled)
}

func compatThoughtSignatureEnabled(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	enabled, _ := ctx.Value(compatThoughtSignatureContextKey{}).(bool)
	return enabled
}

// ConvertAnthropicResponseToGeminiParams holds parameters for response conversion
// It also carries minimal streaming state across calls to assemble tool_use input_json_delta.
// This structure maintains state information needed for proper conversion of streaming responses
// from Claude Code format to Gemini format, particularly for handling tool calls that span
// multiple streaming events.
type ConvertAnthropicResponseToGeminiParams struct {
	Model             string
	CreatedAt         int64
	ResponseID        string
	LastStorageOutput []byte
	IsStreaming       bool

	// Streaming state for tool_use assembly
	// Keyed by content_block index from Claude SSE events
	ToolUseNames             map[int]string           // function/tool name per block index
	ToolUseArgs              map[int]*strings.Builder // accumulates partial_json across deltas
	ToolUseIDs               map[int]string           // tool use ID per block index
	PendingToolCallSignature string                   // compat-mode thoughtSignature awaiting attachment to the first functionCall
	HasPendingThinkingSig    bool                     // compat-mode signature from content_block_start awaiting block stop
	PendingThinkingIdx       int                      // content_block index for PendingThinkingSig
	PendingThinkingSig       string                   // encoded compat-mode signature deferred until block stop
}

// ConvertClaudeResponseToGemini converts Claude Code streaming response format to Gemini format.
// This function processes various Claude Code event types and transforms them into Gemini-compatible JSON responses.
// It handles text content, tool calls, reasoning content, and usage metadata, outputting responses that match
// the Gemini API format. The function supports incremental updates for streaming responses and maintains
// state information to properly assemble multi-part tool calls.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response
//   - rawJSON: The raw JSON response from the Claude Code API
//   - param: A pointer to a parameter object for maintaining state between calls
//
// Returns:
//   - [][]byte: A slice of Gemini-compatible JSON responses
func ConvertClaudeResponseToGemini(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	if *param == nil {
		*param = &ConvertAnthropicResponseToGeminiParams{
			Model:      modelName,
			CreatedAt:  0,
			ResponseID: "",
		}
	}
	compat := compatThoughtSignatureEnabled(ctx)
	params := (*param).(*ConvertAnthropicResponseToGeminiParams)

	if !bytes.HasPrefix(rawJSON, dataTag) {
		return [][]byte{}
	}
	rawJSON = bytes.TrimSpace(rawJSON[5:])

	root := util.ParseGJSONBytesNoCopy(rawJSON)
	eventType := root.Get("type").String()

	// Base Gemini response template with default values
	templateDoc := ojson.NewDoc([]byte(`{"candidates":[{"content":{"role":"model","parts":[]}}],"usageMetadata":{"trafficType":"PROVISIONED_THROUGHPUT"},"modelVersion":"","createTime":"","responseId":""}`))

	// Set model version
	if (*param).(*ConvertAnthropicResponseToGeminiParams).Model != "" {
		// Map Claude model names back to Gemini model names
		_ = templateDoc.Set("modelVersion", (*param).(*ConvertAnthropicResponseToGeminiParams).Model)
	}

	// Set response ID and creation time
	if (*param).(*ConvertAnthropicResponseToGeminiParams).ResponseID != "" {
		_ = templateDoc.Set("responseId", (*param).(*ConvertAnthropicResponseToGeminiParams).ResponseID)
	}

	// Set creation time to current time if not provided
	if (*param).(*ConvertAnthropicResponseToGeminiParams).CreatedAt == 0 {
		(*param).(*ConvertAnthropicResponseToGeminiParams).CreatedAt = time.Now().Unix()
	}
	_ = templateDoc.Set("createTime", time.Unix((*param).(*ConvertAnthropicResponseToGeminiParams).CreatedAt, 0).Format(time.RFC3339Nano))

	flushDeferredThinkingSig := func(doc *ojson.Doc) bool {
		if !compat || !params.HasPendingThinkingSig {
			return false
		}
		partDoc := ojson.NewDocString(`{"thought":true,"thoughtSignature":""}`)
		_ = partDoc.Set("thoughtSignature", params.PendingThinkingSig)
		_ = doc.SetRawBytes("candidates.0.content.parts.-1", partDoc.Bytes())
		params.HasPendingThinkingSig = false
		params.PendingThinkingIdx = 0
		params.PendingThinkingSig = ""
		return true
	}

	switch eventType {
	case "message_start":
		// Initialize response with message metadata when a new message begins
		params.PendingToolCallSignature = ""
		params.HasPendingThinkingSig = false
		params.PendingThinkingIdx = 0
		params.PendingThinkingSig = ""
		if message := root.Get("message"); message.Exists() {
			params.ResponseID = strings.Clone(message.Get("id").String())
			params.Model = strings.Clone(message.Get("model").String())
		}
		return [][]byte{}

	case "content_block_start":
		// Start of a content block - record tool_use name by index for functionCall assembly
		hasStartParts := flushDeferredThinkingSig(templateDoc)
		if cb := root.Get("content_block"); cb.Exists() {
			if cb.Get("type").String() == "tool_use" {
				idx := int(root.Get("index").Int())
				if (*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseNames == nil {
					(*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseNames = map[int]string{}
				}
				if name := cb.Get("name"); name.Exists() {
					(*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseNames[idx] = strings.Clone(name.String())
				}
				if toolID := cb.Get("id").String(); toolID != "" {
					if (*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseIDs == nil {
						(*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseIDs = map[int]string{}
					}
					(*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseIDs[idx] = strings.Clone(toolID)
				}
			} else if cb.Get("type").String() == "thinking" {
				if compat {
					if thinkingText := cb.Get("thinking"); thinkingText.Exists() && thinkingText.String() != "" {
						thinkingPartDoc := ojson.NewDocString(`{"thought":true,"text":""}`)
						_ = thinkingPartDoc.Set("text", thinkingText.String())
						_ = templateDoc.SetRawBytes("candidates.0.content.parts.-1", thinkingPartDoc.Bytes())
						hasStartParts = true
					}
					if sig := cb.Get("signature"); sig.Exists() && sig.String() != "" {
						if encodedSig := encodeClaudeGeminiCompatThoughtSignature(sig.String()); encodedSig != "" {
							params.PendingToolCallSignature = strings.Clone(encodedSig)
							params.HasPendingThinkingSig = true
							params.PendingThinkingIdx = int(root.Get("index").Int())
							params.PendingThinkingSig = strings.Clone(encodedSig)
						}
					}
				} else if sig := cb.Get("signature"); sig.Exists() && sig.String() != "" {
					if thinkingPart := geminiCompatibleThoughtSignaturePart(sig.String()); len(thinkingPart) > 0 {
						_ = templateDoc.SetRawBytes("candidates.0.content.parts.-1", thinkingPart)
						return [][]byte{templateDoc.Bytes()}
					}
				}
			}
		}
		if hasStartParts {
			return [][]byte{templateDoc.Bytes()}
		}
		return [][]byte{}

	case "content_block_delta":
		// Handle content delta (text, thinking, or tool use arguments)
		if delta := root.Get("delta"); delta.Exists() {
			deltaType := delta.Get("type").String()

			switch deltaType {
			case "text_delta":
				// Regular text content delta for normal response text
				if text := delta.Get("text"); text.Exists() && text.String() != "" {
					flushDeferredThinkingSig(templateDoc)
					textPart := []byte(`{"text":""}`)
					textPart, _ = ojson.SetBytes(textPart, "text", text.String())
					_ = templateDoc.SetRawBytes("candidates.0.content.parts.-1", textPart)
				}
			case "thinking_delta":
				// Thinking/reasoning content delta for models with reasoning capabilities
				if text := delta.Get("thinking"); text.Exists() && text.String() != "" {
					thinkingPart := []byte(`{"thought":true,"text":""}`)
					thinkingPart, _ = ojson.SetBytes(thinkingPart, "text", text.String())
					_ = templateDoc.SetRawBytes("candidates.0.content.parts.-1", thinkingPart)
				}
			case "signature_delta":
				if sig := delta.Get("signature"); sig.Exists() && sig.String() != "" {
					if compat {
						if thinkingPart, encodedSig := geminiCompatThoughtSignaturePart(sig.String()); len(thinkingPart) > 0 {
							params.PendingToolCallSignature = strings.Clone(encodedSig)
							if params.HasPendingThinkingSig && params.PendingThinkingIdx == int(root.Get("index").Int()) {
								params.HasPendingThinkingSig = false
								params.PendingThinkingIdx = 0
								params.PendingThinkingSig = ""
							}
							_ = templateDoc.SetRawBytes("candidates.0.content.parts.-1", thinkingPart)
						} else {
							return [][]byte{}
						}
					} else if thinkingPart := geminiCompatibleThoughtSignaturePart(sig.String()); len(thinkingPart) > 0 {
						_ = templateDoc.SetRawBytes("candidates.0.content.parts.-1", thinkingPart)
					} else {
						return [][]byte{}
					}
				} else if compat {
					return [][]byte{}
				}
			case "input_json_delta":
				// Tool use input delta - accumulate partial_json by index for later assembly at content_block_stop
				idx := int(root.Get("index").Int())
				if (*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseArgs == nil {
					(*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseArgs = map[int]*strings.Builder{}
				}
				b, ok := (*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseArgs[idx]
				if !ok || b == nil {
					bb := &strings.Builder{}
					(*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseArgs[idx] = bb
					b = bb
				}
				if pj := delta.Get("partial_json"); pj.Exists() {
					b.WriteString(pj.String())
				}
				return [][]byte{}
			}
		}
		return [][]byte{templateDoc.Bytes()}

	case "content_block_stop":
		// End of content block - finalize thinking signatures or tool calls if any
		idx := int(root.Get("index").Int())
		if compat && params.HasPendingThinkingSig && params.PendingThinkingIdx == idx {
			flushDeferredThinkingSig(templateDoc)
			return [][]byte{templateDoc.Bytes()}
		}
		// Claude's content_block_stop often doesn't include content_block payload (see docs/response-claude.txt)
		// So we finalize using accumulated state captured during content_block_start and input_json_delta.
		name := ""
		if (*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseNames != nil {
			name = (*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseNames[idx]
		}
		var argsTrim string
		if (*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseArgs != nil {
			if b := (*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseArgs[idx]; b != nil {
				argsTrim = strings.TrimSpace(b.String())
			}
		}
		toolID := ""
		if (*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseIDs != nil {
			toolID = (*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseIDs[idx]
		}
		if name != "" || argsTrim != "" {
			fcDoc := ojson.NewDoc([]byte(`{"functionCall":{"name":"","args":{}}}`))
			if name != "" {
				_ = fcDoc.Set("functionCall.name", name)
			}
			if argsTrim != "" {
				_ = fcDoc.SetRaw("functionCall.args", argsTrim)
			}
			if toolID != "" {
				_ = fcDoc.Set("functionCall.id", toolID)
			}
			if compat && params.PendingToolCallSignature != "" {
				_ = fcDoc.Set("thoughtSignature", params.PendingToolCallSignature)
				params.PendingToolCallSignature = ""
			}
			_ = templateDoc.SetRawBytes("candidates.0.content.parts.-1", fcDoc.Bytes())
			// Do not set candidates.0.finishReason here; message_delta emits the authoritative finishReason.
			outBytes := templateDoc.Bytes()
			(*param).(*ConvertAnthropicResponseToGeminiParams).LastStorageOutput = append([]byte(nil), outBytes...)
			// cleanup used state for this index
			if (*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseArgs != nil {
				delete((*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseArgs, idx)
			}
			if (*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseNames != nil {
				delete((*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseNames, idx)
			}
			if (*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseIDs != nil {
				delete((*param).(*ConvertAnthropicResponseToGeminiParams).ToolUseIDs, idx)
			}
			return [][]byte{outBytes}
		}
		return [][]byte{}

	case "message_delta":
		// Handle message-level changes (like stop reason and usage information)
		flushDeferredThinkingSig(templateDoc)
		_ = templateDoc.Set("candidates.0.finishReason", "STOP")
		if delta := root.Get("delta"); delta.Exists() {
			if stopReason := delta.Get("stop_reason"); stopReason.Exists() && stopReason.String() == "max_tokens" {
				_ = templateDoc.Set("candidates.0.finishReason", "MAX_TOKENS")
			}
		}

		if usage := root.Get("usage"); usage.Exists() {
			// Basic token counts for prompt and completion
			inputTokens := usage.Get("input_tokens").Int()
			outputTokens := usage.Get("output_tokens").Int()

			// Set basic usage metadata according to Gemini API specification
			_ = templateDoc.Set("usageMetadata.promptTokenCount", inputTokens)
			_ = templateDoc.Set("usageMetadata.candidatesTokenCount", outputTokens)
			_ = templateDoc.Set("usageMetadata.totalTokenCount", inputTokens+outputTokens)

			// Add cache-related token counts if present (Claude Code API cache fields)
			if cacheCreationTokens := usage.Get("cache_creation_input_tokens"); cacheCreationTokens.Exists() {
				_ = templateDoc.Set("usageMetadata.cachedContentTokenCount", cacheCreationTokens.Int())
			}
			if cacheReadTokens := usage.Get("cache_read_input_tokens"); cacheReadTokens.Exists() {
				// Add cache read tokens to cached content count
				existingCacheTokens := usage.Get("cache_creation_input_tokens").Int()
				totalCacheTokens := existingCacheTokens + cacheReadTokens.Int()
				_ = templateDoc.Set("usageMetadata.cachedContentTokenCount", totalCacheTokens)
			}

			// Add thinking tokens if present (for models with reasoning capabilities)
			if thinkingTokens := usage.Get("thinking_tokens"); thinkingTokens.Exists() {
				_ = templateDoc.Set("usageMetadata.thoughtsTokenCount", thinkingTokens.Int())
			}

			// Set traffic type (required by Gemini API)
			_ = templateDoc.Set("usageMetadata.trafficType", "PROVISIONED_THROUGHPUT")
		}

		return [][]byte{templateDoc.Bytes()}
	case "message_stop":
		// Final message with usage information - no additional output needed
		return [][]byte{}
	case "error":
		// Handle error responses and convert to Gemini error format
		errorMsg := root.Get("error.message").String()
		if errorMsg == "" {
			errorMsg = "Unknown error occurred"
		}

		// Create error response in Gemini format
		errorResponse := []byte(`{"error":{"code":400,"message":"","status":"INVALID_ARGUMENT"}}`)
		errorResponse, _ = ojson.SetBytes(errorResponse, "error.message", errorMsg)
		return [][]byte{errorResponse}

	default:
		// Unknown event type, return empty response
		return [][]byte{}
	}
}

type claudeGeminiUsageTokens struct {
	inputTokens              int64
	outputTokens             int64
	cacheCreationInputTokens int64
	cacheReadInputTokens     int64
	thinkingTokens           int64
	hasCacheReadTokens       bool
	hasThinkingTokens        bool
	hasUsage                 bool
}

func (u *claudeGeminiUsageTokens) merge(usage ojson.Result) {
	if !usage.Exists() || !usage.IsObject() {
		return
	}
	u.hasUsage = true
	if inputTokens := usage.Get("input_tokens"); inputTokens.Exists() {
		u.inputTokens = inputTokens.Int()
	}
	if outputTokens := usage.Get("output_tokens"); outputTokens.Exists() {
		u.outputTokens = outputTokens.Int()
	}
	if cacheCreationTokens := usage.Get("cache_creation_input_tokens"); cacheCreationTokens.Exists() {
		u.cacheCreationInputTokens = cacheCreationTokens.Int()
	}
	if cacheReadTokens := usage.Get("cache_read_input_tokens"); cacheReadTokens.Exists() {
		u.cacheReadInputTokens = cacheReadTokens.Int()
		u.hasCacheReadTokens = true
	}
	if thinkingTokens := usage.Get("thinking_tokens"); thinkingTokens.Exists() {
		u.thinkingTokens = thinkingTokens.Int()
		u.hasThinkingTokens = true
	} else if nestedThinkingTokens := usage.Get("output_tokens_details.thinking_tokens"); nestedThinkingTokens.Exists() {
		u.thinkingTokens = nestedThinkingTokens.Int()
		u.hasThinkingTokens = true
	}
}

// ConvertClaudeResponseToGeminiNonStream converts a non-streaming Claude Code response to a non-streaming Gemini response.
// This function processes the complete Claude Code response and transforms it into a single Gemini-compatible
// JSON response. It handles message content, tool calls, reasoning content, and usage metadata, combining all
// the information into a single response that matches the Gemini API format.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response
//   - rawJSON: The raw JSON response from the Claude Code API
//   - param: A pointer to a parameter object for the conversion (unused in current implementation)
//
// Returns:
//   - []byte: A Gemini-compatible JSON response containing all message content and metadata
func ConvertClaudeResponseToGeminiNonStream(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, _ *any) []byte {
	compat := compatThoughtSignatureEnabled(ctx)
	rawJSON, _ = translatorcommon.ClaudeMessagesJSONToSSE(rawJSON)

	// Base Gemini response template for non-streaming with default values
	templateDoc := ojson.NewDoc([]byte(`{"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP"}],"usageMetadata":{"trafficType":"PROVISIONED_THROUGHPUT"},"modelVersion":"","createTime":"","responseId":""}`))

	// Set model version
	_ = templateDoc.Set("modelVersion", modelName)

	streamingEvents := make([][]byte, 0)
	remaining := rawJSON
	for len(remaining) > 0 {
		var line []byte
		idx := bytes.IndexByte(remaining, '\n')
		if idx >= 0 {
			line = remaining[:idx]
			remaining = remaining[idx+1:]
		} else {
			line = remaining
			remaining = nil
		}
		line = bytes.TrimRight(line, "\r")
		if bytes.HasPrefix(line, dataTag) {
			jsonData := bytes.TrimSpace(line[5:])
			streamingEvents = append(streamingEvents, jsonData)
		}
	}
	// log.Debug("streamingEvents: ", streamingEvents)
	// log.Debug("rawJSON: ", string(rawJSON))

	// Initialize parameters for streaming conversion with proper state management
	newParam := &ConvertAnthropicResponseToGeminiParams{
		Model:             modelName,
		CreatedAt:         0,
		ResponseID:        "",
		LastStorageOutput: nil,
		IsStreaming:       false,
		ToolUseNames:      nil,
		ToolUseArgs:       nil,
		ToolUseIDs:        nil,
	}

	// Process each streaming event and collect parts
	var allParts [][]byte
	var usageTokens claudeGeminiUsageTokens
	var finishReason string
	var responseID string
	var createdAt int64
	var compatThinkingText strings.Builder
	compatThinkingOpen := false
	compatThinkingIdx := -1
	compatThinkingSig := ""
	flushCompatThinking := func() {
		if !compatThinkingOpen {
			return
		}
		thinkingText := compatThinkingText.String()
		thinkingSig := compatThinkingSig
		compatThinkingOpen = false
		compatThinkingIdx = -1
		compatThinkingText.Reset()
		compatThinkingSig = ""
		if thinkingText == "" && thinkingSig == "" {
			return
		}
		thoughtPartDoc := ojson.NewDoc([]byte(`{"thought":true,"text":""}`))
		_ = thoughtPartDoc.Set("text", thinkingText)
		if thinkingSig != "" {
			_ = thoughtPartDoc.Set("thoughtSignature", thinkingSig)
		}
		allParts = append(allParts, thoughtPartDoc.Bytes())
	}

	for _, eventData := range streamingEvents {
		if len(eventData) == 0 {
			continue
		}

		root := util.ParseGJSONBytesNoCopy(eventData)
		eventType := root.Get("type").String()

		switch eventType {
		case "message_start":
			// Extract response metadata including ID, model, creation time, and initial usage
			flushCompatThinking()
			newParam.PendingToolCallSignature = ""
			if message := root.Get("message"); message.Exists() {
				responseID = message.Get("id").String()
				newParam.ResponseID = responseID
				newParam.Model = message.Get("model").String()

				// Set creation time to current time if not provided
				createdAt = time.Now().Unix()
				newParam.CreatedAt = createdAt

				usageTokens.merge(message.Get("usage"))
			}

		case "content_block_start":
			// Prepare for content block; record tool_use name by index for later functionCall assembly
			if compat {
				flushCompatThinking()
			}
			idx := int(root.Get("index").Int())
			if cb := root.Get("content_block"); cb.Exists() {
				if cb.Get("type").String() == "tool_use" {
					if newParam.ToolUseNames == nil {
						newParam.ToolUseNames = map[int]string{}
					}
					if name := cb.Get("name"); name.Exists() {
						newParam.ToolUseNames[idx] = name.String()
					}
					if toolID := cb.Get("id").String(); toolID != "" {
						if newParam.ToolUseIDs == nil {
							newParam.ToolUseIDs = map[int]string{}
						}
						newParam.ToolUseIDs[idx] = toolID
					}
				} else if cb.Get("type").String() == "thinking" {
					if compat {
						compatThinkingOpen = true
						compatThinkingIdx = idx
						if thinkingText := cb.Get("thinking"); thinkingText.Exists() && thinkingText.String() != "" {
							compatThinkingText.WriteString(thinkingText.String())
						}
						if sig := cb.Get("signature"); sig.Exists() && sig.String() != "" {
							if encodedSig := encodeClaudeGeminiCompatThoughtSignature(sig.String()); encodedSig != "" {
								compatThinkingSig = strings.Clone(encodedSig)
								newParam.PendingToolCallSignature = strings.Clone(encodedSig)
							}
						}
					} else if sig := cb.Get("signature"); sig.Exists() && sig.String() != "" {
						if partJSON := geminiCompatibleThoughtSignaturePart(sig.String()); len(partJSON) > 0 {
							allParts = append(allParts, partJSON)
						}
					}
				}
			}
			continue

		case "content_block_delta":
			// Handle content delta (text, thinking, or tool input)
			if delta := root.Get("delta"); delta.Exists() {
				deltaType := delta.Get("type").String()
				switch deltaType {
				case "text_delta":
					// Process regular text content
					if text := delta.Get("text"); text.Exists() && text.String() != "" {
						if compat {
							flushCompatThinking()
						}
						partJSON := []byte(`{"text":""}`)
						partJSON, _ = ojson.SetBytes(partJSON, "text", text.String())
						allParts = append(allParts, partJSON)
					}
				case "thinking_delta":
					// Process reasoning/thinking content
					if text := delta.Get("thinking"); text.Exists() && text.String() != "" {
						if compat {
							idx := int(root.Get("index").Int())
							if compatThinkingOpen && compatThinkingIdx != idx {
								flushCompatThinking()
							}
							compatThinkingOpen = true
							compatThinkingIdx = idx
							compatThinkingText.WriteString(text.String())
						} else {
							partJSON := []byte(`{"thought":true,"text":""}`)
							partJSON, _ = ojson.SetBytes(partJSON, "text", text.String())
							allParts = append(allParts, partJSON)
						}
					}
				case "signature_delta":
					if sig := delta.Get("signature"); sig.Exists() && sig.String() != "" {
						if compat {
							if encodedSig := encodeClaudeGeminiCompatThoughtSignature(sig.String()); encodedSig != "" {
								idx := int(root.Get("index").Int())
								if compatThinkingOpen && compatThinkingIdx != idx {
									flushCompatThinking()
								}
								compatThinkingOpen = true
								compatThinkingIdx = idx
								compatThinkingSig = strings.Clone(encodedSig)
								newParam.PendingToolCallSignature = strings.Clone(encodedSig)
							}
						} else if partJSON := geminiCompatibleThoughtSignaturePart(sig.String()); len(partJSON) > 0 {
							allParts = append(allParts, partJSON)
						}
					}
				case "input_json_delta":
					// accumulate args partial_json for this index
					idx := int(root.Get("index").Int())
					if newParam.ToolUseArgs == nil {
						newParam.ToolUseArgs = map[int]*strings.Builder{}
					}
					if _, ok := newParam.ToolUseArgs[idx]; !ok || newParam.ToolUseArgs[idx] == nil {
						newParam.ToolUseArgs[idx] = &strings.Builder{}
					}
					if pj := delta.Get("partial_json"); pj.Exists() {
						newParam.ToolUseArgs[idx].WriteString(pj.String())
					}
				}
			}

		case "content_block_stop":
			// Handle tool use completion by assembling accumulated arguments
			idx := int(root.Get("index").Int())
			if compat && compatThinkingOpen && compatThinkingIdx == idx {
				flushCompatThinking()
			}
			// Claude's content_block_stop often doesn't include content_block payload (see docs/response-claude.txt)
			// So we finalize using accumulated state captured during content_block_start and input_json_delta.
			name := ""
			if newParam.ToolUseNames != nil {
				name = newParam.ToolUseNames[idx]
			}
			var argsTrim string
			if newParam.ToolUseArgs != nil {
				if b := newParam.ToolUseArgs[idx]; b != nil {
					argsTrim = strings.TrimSpace(b.String())
				}
			}
			toolID := ""
			if newParam.ToolUseIDs != nil {
				toolID = newParam.ToolUseIDs[idx]
			}
			if name != "" || argsTrim != "" {
				fcDoc := ojson.NewDoc([]byte(`{"functionCall":{"name":"","args":{}}}`))
				if name != "" {
					_ = fcDoc.Set("functionCall.name", name)
				}
				if argsTrim != "" {
					_ = fcDoc.SetRaw("functionCall.args", argsTrim)
				}
				if toolID != "" {
					_ = fcDoc.Set("functionCall.id", toolID)
				}
				if compat && newParam.PendingToolCallSignature != "" {
					_ = fcDoc.Set("thoughtSignature", newParam.PendingToolCallSignature)
					newParam.PendingToolCallSignature = ""
				}
				allParts = append(allParts, fcDoc.Bytes())
				// cleanup used state for this index
				if newParam.ToolUseArgs != nil {
					delete(newParam.ToolUseArgs, idx)
				}
				if newParam.ToolUseNames != nil {
					delete(newParam.ToolUseNames, idx)
				}
				if newParam.ToolUseIDs != nil {
					delete(newParam.ToolUseIDs, idx)
				}
			}

		case "message_delta":
			if delta := root.Get("delta"); delta.Exists() {
				if stopReason := delta.Get("stop_reason").String(); stopReason != "" {
					if stopReason == "max_tokens" {
						finishReason = "MAX_TOKENS"
					} else {
						finishReason = "STOP"
					}
				}
			}
			usageTokens.merge(root.Get("usage"))
		}
	}

	// Set response metadata
	if finishReason != "" {
		_ = templateDoc.Set("candidates.0.finishReason", finishReason)
	}
	if responseID != "" {
		_ = templateDoc.Set("responseId", responseID)
	}
	if createdAt > 0 {
		_ = templateDoc.Set("createTime", time.Unix(createdAt, 0).Format(time.RFC3339Nano))
	}

	flushCompatThinking()

	// Consolidate consecutive text parts (and thinking parts outside compat mode,
	// where thinking blocks are already assembled along Claude content-block boundaries).
	consolidatedParts := consolidatePartsWithMode(allParts, !compat)

	// Set the consolidated parts array
	if len(consolidatedParts) > 0 {
		_ = templateDoc.SetRawBytes("candidates.0.content.parts", translatorcommon.JoinRawArray(consolidatedParts))
	}

	// Set usage metadata
	if usageTokens.hasUsage {
		promptTokens := usageTokens.inputTokens + usageTokens.cacheCreationInputTokens + usageTokens.cacheReadInputTokens
		candidatesTokens := usageTokens.outputTokens
		totalTokens := promptTokens + usageTokens.outputTokens
		if usageTokens.hasThinkingTokens {
			candidatesTokens = usageTokens.outputTokens - usageTokens.thinkingTokens
			if candidatesTokens < 0 {
				candidatesTokens = 0
			}
		}
		_ = templateDoc.Set("usageMetadata.promptTokenCount", promptTokens)
		_ = templateDoc.Set("usageMetadata.candidatesTokenCount", candidatesTokens)
		_ = templateDoc.Set("usageMetadata.totalTokenCount", totalTokens)
		if usageTokens.hasCacheReadTokens {
			_ = templateDoc.Set("usageMetadata.cachedContentTokenCount", usageTokens.cacheReadInputTokens)
		}
		if usageTokens.hasThinkingTokens {
			_ = templateDoc.Set("usageMetadata.thoughtsTokenCount", usageTokens.thinkingTokens)
		}
		_ = templateDoc.Set("usageMetadata.trafficType", "PROVISIONED_THROUGHPUT")
	}

	return templateDoc.Bytes()
}

func GeminiTokenCount(ctx context.Context, count int64) []byte {
	return translatorcommon.GeminiTokenCountJSON(count)
}

// geminiCompatibleThoughtSignaturePart omits incompatible signatures rather
// than emitting a function-call bypass sentinel in a thought part's byte field.
func geminiCompatibleThoughtSignaturePart(rawSignature string) []byte {
	signature := sigcompat.GeminiReplaySignatureOrBypass(rawSignature, sigcompat.SignatureBlockKindGeminiModelPart)
	if sigcompat.IsGeminiThoughtSignatureBypass(signature) {
		return nil
	}
	if _, errDecode := base64.StdEncoding.DecodeString(signature); errDecode != nil {
		decoded, errRawDecode := base64.RawStdEncoding.DecodeString(signature)
		if errRawDecode != nil {
			return nil
		}
		signature = base64.StdEncoding.EncodeToString(decoded)
	}
	partDoc := ojson.NewDocString(`{"thought":true,"thoughtSignature":""}`)
	_ = partDoc.Set("thoughtSignature", signature)
	return partDoc.Bytes()
}

// encodeClaudeGeminiCompatThoughtSignature formats an upstream Claude thinking
// signature for Gemini's bytes-typed thoughtSignature wire field under
// compatibility mode. Standard padded base64 signatures pass through verbatim;
// unpadded or non-base64 opaque tokens are wrapped in a versioned carrier so
// Gemini SDK []byte decoding succeeds and request replay recovers the exact value.
func encodeClaudeGeminiCompatThoughtSignature(rawSignature string) string {
	trimmed := strings.TrimSpace(rawSignature)
	if trimmed == "" || sigcompat.IsCodexCommentarySignatureMarker(trimmed) {
		return ""
	}
	if rawSignature == trimmed && !strings.ContainsAny(rawSignature, "\r\n") {
		if decoded, errDecode := base64.StdEncoding.DecodeString(rawSignature); errDecode == nil &&
			len(decoded) > 0 &&
			base64.StdEncoding.EncodeToString(decoded) == rawSignature &&
			!bytes.HasPrefix(decoded, []byte(claudeGeminiCompatSignatureCarrierPrefix)) {
			return rawSignature
		}
	}
	return base64.StdEncoding.EncodeToString([]byte(claudeGeminiCompatSignatureCarrierPrefix + rawSignature))
}

// decodeClaudeGeminiCompatThoughtSignature recovers the upstream Claude thinking
// signature from a Gemini thoughtSignature field in compatibility mode.
func decodeClaudeGeminiCompatThoughtSignature(rawSignature string) string {
	trimmed := strings.TrimSpace(rawSignature)
	if trimmed == "" {
		return ""
	}
	if !strings.ContainsAny(trimmed, "\r\n") {
		if decoded, errDecode := base64.StdEncoding.DecodeString(trimmed); errDecode == nil && bytes.HasPrefix(decoded, []byte(claudeGeminiCompatSignatureCarrierPrefix)) {
			unwrapped := string(decoded[len(claudeGeminiCompatSignatureCarrierPrefix):])
			if sigcompat.IsCodexCommentarySignatureMarker(strings.TrimSpace(unwrapped)) {
				return ""
			}
			return unwrapped
		}
	}
	if sigcompat.IsCodexCommentarySignatureMarker(trimmed) {
		return ""
	}
	return rawSignature
}

func geminiCompatThoughtSignaturePart(rawSignature string) ([]byte, string) {
	signature := encodeClaudeGeminiCompatThoughtSignature(rawSignature)
	if signature == "" {
		return nil, ""
	}
	partDoc := ojson.NewDocString(`{"thought":true,"thoughtSignature":""}`)
	_ = partDoc.Set("thoughtSignature", signature)
	return partDoc.Bytes(), signature
}

// consolidateParts merges consecutive text parts and thinking parts to create a cleaner response.
// This function processes the parts array to combine adjacent text elements and thinking elements
// into single consolidated parts, which results in a more readable and efficient response structure.
// Tool calls and other non-text parts are preserved as separate elements.
func consolidateParts(parts [][]byte) [][]byte {
	return consolidatePartsWithMode(parts, true)
}

func consolidatePartsWithMode(parts [][]byte, mergeThoughts bool) [][]byte {
	if len(parts) == 0 {
		return parts
	}

	var consolidated [][]byte
	var currentTextPart strings.Builder
	var currentThoughtPart strings.Builder
	var currentThoughtSignature string
	var hasText, hasThought bool

	flushText := func() {
		// Flush accumulated text content to the consolidated parts array
		if hasText && currentTextPart.Len() > 0 {
			textPartJSON := []byte(`{"text":""}`)
			textPartJSON, _ = ojson.SetBytes(textPartJSON, "text", currentTextPart.String())
			consolidated = append(consolidated, textPartJSON)
			currentTextPart.Reset()
			hasText = false
		}
	}

	flushThought := func() {
		// Flush accumulated thinking content to the consolidated parts array
		if hasThought && (currentThoughtPart.Len() > 0 || currentThoughtSignature != "") {
			thoughtPartDoc := ojson.NewDoc([]byte(`{"thought":true,"text":""}`))
			_ = thoughtPartDoc.Set("text", currentThoughtPart.String())
			if currentThoughtSignature != "" {
				_ = thoughtPartDoc.Set("thoughtSignature", currentThoughtSignature)
			}
			consolidated = append(consolidated, thoughtPartDoc.Bytes())
			currentThoughtPart.Reset()
			currentThoughtSignature = ""
			hasThought = false
		}
	}

	for _, partJSON := range parts {
		part := util.ParseGJSONBytesNoCopy(partJSON)
		if !part.Exists() || !part.IsObject() {
			// Flush any pending parts and add this non-text part
			flushText()
			flushThought()
			consolidated = append(consolidated, partJSON)
			continue
		}

		thought := part.Get("thought")
		if mergeThoughts && thought.Exists() && thought.Type == ojson.True {
			// This is a thinking part - flush any pending text first
			flushText() // Flush any pending text first

			if text := part.Get("text"); text.Exists() && text.Type == ojson.String {
				currentThoughtPart.WriteString(text.String())
				hasThought = true
			}
			if sig := part.Get("thoughtSignature"); sig.Exists() && sig.Type == ojson.String && sig.String() != "" {
				currentThoughtSignature = sig.String()
				hasThought = true
			}
		} else if (!thought.Exists() || thought.Type != ojson.True) && part.Get("text").Exists() && part.Get("text").Type == ojson.String {
			text := part.Get("text")
			// This is a regular text part - flush any pending thought first
			flushThought() // Flush any pending thought first

			currentTextPart.WriteString(text.String())
			hasText = true
		} else {
			// This is some other type of part (like function call) - flush both text and thought
			flushText()
			flushThought()
			consolidated = append(consolidated, partJSON)
		}
	}

	// Flush any remaining parts
	flushThought() // Flush thought first to maintain order
	flushText()

	return consolidated
}

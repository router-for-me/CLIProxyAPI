// Package claude provides response translation functionality for Codex to Claude Code API compatibility.
// This package handles the conversion of Codex API responses into Claude Code-compatible
// Server-Sent Events (SSE) format, implementing a sophisticated state machine that manages
// different response types including text content, thinking processes, and function calls.
// The translation ensures proper sequencing of SSE events and maintains state across
// multiple response chunks to provide a seamless streaming experience.
package claude

import (
	"bytes"
	"context"
	"math"
	"strings"

	"github.com/MoeForge/moego/ojson"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

var (
	dataTag = []byte("data:")
)

// codexThinkingSummaryPartSeparator joins consecutive reasoning summary parts inside
// the single thinking block that represents one Codex reasoning item.
const codexThinkingSummaryPartSeparator = "\n\n"

// codexCommentarySignatureMarker is the CLIProxyAPI-internal marker carried in
// the signature field of the thinking block that relays a Codex commentary
// message. The shared definition lives in the signature package so every
// Claude history consumer recognizes and strips it before it can reach an
// upstream.
const codexCommentarySignatureMarker = sigcompat.CodexCommentarySignatureMarker

// ConvertCodexResponseToClaudeParams holds parameters for response conversion.
type ConvertCodexResponseToClaudeParams struct {
	// ShortToOriginalToolNames maps shortened upstream tool names back to the
	// client-declared names. It is resolved once per stream on first tool use;
	// callers pass the same request bytes for the stream's lifetime.
	ShortToOriginalToolNames map[string]string
	ToolNamesResolved        bool
	HasEmittedToolUse        bool
	BlockIndex               int
	HasTextDelta             bool
	TextBlockOpen            bool
	// CommentaryMessageOpen is set while the current `message` output item carries
	// phase "commentary": a preamble GPT-5.x emits before its final_answer item.
	// Its text goes into a thinking block, so clients that render or speak text
	// blocks get the answer once instead of the preamble followed by the answer.
	CommentaryMessageOpen   bool
	PublicCommentaryText    strings.Builder
	VisiblePublicCommentary bool
	ThinkingBlockOpen       bool
	ThinkingSignature       string
	ThinkingSummarySeen     bool
	WebSearchToolUseIDs     map[string]struct{}
	WebSearchToolResultIDs  map[string]struct{}
	LastWebSearchToolUseID  string
	FunctionCalls           map[string]*codexFunctionCallStream
	FunctionCallQueue       []*codexFunctionCallStream
	ActiveFunctionCall      *codexFunctionCallStream
	LastFunctionCall        *codexFunctionCallStream
	DeferredStreamEvents    [][]byte
}

type codexFunctionCallStream struct {
	CallID                    string
	Name                      string
	BlockIndex                int
	Arguments                 strings.Builder
	EmittedArgumentsLength    int
	HasReceivedArgumentsDelta bool
	EmitInitialEmptyDelta     bool
	Started                   bool
	Done                      bool
	Closed                    bool
}

// ConvertCodexResponseToClaude performs sophisticated streaming response format conversion.
// This function implements a complex state machine that translates Codex API responses
// into Claude Code-compatible Server-Sent Events (SSE) format. It manages different response types
// and handles state transitions between content blocks, thinking processes, and function calls.
//
// Response type states: 0=none, 1=content, 2=thinking, 3=function
// The function maintains state across multiple calls to ensure proper SSE event sequencing.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response (unused in current implementation)
//   - rawJSON: The raw JSON response from the Codex API
//   - param: A pointer to a parameter object for maintaining state between calls
//
// Returns:
//   - [][]byte: A slice of Claude Code-compatible JSON responses
func ConvertCodexResponseToClaude(ctx context.Context, _ string, originalRequestRawJSON, _ []byte, rawJSON []byte, param *any) [][]byte {
	if *param == nil {
		*param = &ConvertCodexResponseToClaudeParams{
			BlockIndex:              0,
			VisiblePublicCommentary: translatorcommon.VisibleCodexCommentary(ctx),
		}
	}

	if !bytes.HasPrefix(rawJSON, dataTag) {
		return [][]byte{}
	}
	streamEventRawJSON := bytes.Clone(rawJSON)
	rawJSON = bytes.TrimSpace(rawJSON[5:])

	output := make([]byte, 0, 512)
	rootResult := util.ParseGJSONBytesNoCopy(rawJSON)
	params := (*param).(*ConvertCodexResponseToClaudeParams)

	typeResult := rootResult.Get("type")
	typeStr := typeResult.String()
	if params.ActiveFunctionCall != nil && shouldDeferCodexStreamEvent(typeStr, rootResult) {
		params.DeferredStreamEvents = append(params.DeferredStreamEvents, streamEventRawJSON)
		return [][]byte{}
	}
	var template []byte

	switch typeStr {
	case "error":
		output = append(output, codexStreamErrorToClaudeError(rootResult)...)
	case "response.created":
		templateDoc := ojson.NewDocString(`{"type":"message_start","message":{"id":"","type":"message","role":"assistant","model":"claude-opus-4-1-20250805","stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0},"content":[],"stop_reason":null}}`)
		_ = templateDoc.Set("message.model", rootResult.Get("response.model").String())
		_ = templateDoc.Set("message.id", rootResult.Get("response.id").String())
		template = templateDoc.Bytes()

		output = translatorcommon.AppendSSEEventBytes(output, "message_start", template, 2)
	case "response.reasoning_summary_part.added":
		output = append(output, stopCodexTextBlock(params)...)
		output = append(output, finalizeCodexCommentaryBlock(params)...)
		params.CommentaryMessageOpen = false
		// Codex splits a single reasoning item into several summary parts, but only
		// output_item.done carries that item's final encrypted_content. Keep one
		// thinking block open for the whole item and separate the parts with a blank
		// line, so the only signature ever emitted is the final one.
		if params.ThinkingBlockOpen {
			output = append(output, appendCodexThinkingDelta(params, codexThinkingSummaryPartSeparator)...)
		} else {
			output = append(output, startCodexThinkingBlock(params)...)
		}
		params.ThinkingSummarySeen = true
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		output = append(output, stopCodexTextBlock(params)...)
		output = append(output, finalizeCodexCommentaryBlock(params)...)
		params.CommentaryMessageOpen = false
		output = append(output, startCodexThinkingBlock(params)...)
		output = append(output, appendCodexThinkingDelta(params, rootResult.Get("delta").String())...)
		params.ThinkingSummarySeen = true
	case "response.reasoning_summary_part.done":
		// Intentionally does not close the thinking block: it stays open until
		// output_item.done delivers the reasoning item's final encrypted_content.
	case "response.content_part.added":
		if pt := rootResult.Get("part.type").String(); pt == "output_text" || pt == "refusal" {
			if params.CommentaryMessageOpen {
				output = append(output, startCodexThinkingBlock(params)...)
			} else {
				output = append(output, finalizeCodexThinkingBlock(params)...)
				output = append(output, startCodexTextBlock(params)...)
			}
		} else {
			output = append(output, finalizeCodexThinkingBlock(params)...)
		}
	case "response.output_text.delta", "response.refusal.delta":
		deltaText := rootResult.Get("delta").String()
		if deltaText != "" {
			params.HasTextDelta = true
		}
		if params.CommentaryMessageOpen {
			output = append(output, startCodexThinkingBlock(params)...)
			output = append(output, appendCodexThinkingDelta(params, deltaText)...)
			break
		}
		output = append(output, finalizeCodexThinkingBlock(params)...)
		output = append(output, startCodexTextBlock(params)...)
		templateDoc := ojson.NewDocString(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":""}}`)
		_ = templateDoc.Set("index", params.BlockIndex)
		_ = templateDoc.Set("delta.text", deltaText)
		template = templateDoc.Bytes()

		output = translatorcommon.AppendSSEEventBytes(output, "content_block_delta", template, 2)
	case "response.content_part.done":
		if pt := rootResult.Get("part.type").String(); pt == "output_text" || pt == "refusal" {
			if params.CommentaryMessageOpen {
				output = append(output, finalizeCodexCommentaryBlock(params)...)
			} else {
				output = append(output, stopCodexTextBlock(params)...)
			}
		}
	case "response.web_search_call.searching", "response.web_search_call.completed", "response.web_search_call.in_progress":
		// Wait for populated web_search_call items on output_item.done.
	case "response.completed", "response.incomplete":
		templateDoc := ojson.NewDocString(`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"input_tokens":0,"output_tokens":0}}`)
		responseData := rootResult.Get("response")
		output = append(output, finalizeCodexThinkingBlock(params)...)
		output = append(output, stopCodexTextBlock(params)...)
		output = appendCodexFunctionCallsFromTerminal(output, params, originalRequestRawJSON, responseData)
		output = appendDeferredCodexStreamEvents(output, originalRequestRawJSON, param)
		output = append(output, finalizeCodexThinkingBlock(params)...)
		output = append(output, stopCodexTextBlock(params)...)
		_ = templateDoc.Set("delta.stop_reason", mapCodexStopReasonToClaude(codexStopReason(responseData), params.HasEmittedToolUse))
		setClaudeStopSequenceDoc(templateDoc, "delta.stop_sequence", responseData)
		inputTokens, outputTokens, cachedTokens, cacheWriteTokens := extractResponsesUsage(responseData.Get("usage"))
		_ = templateDoc.Set("usage.input_tokens", inputTokens)
		_ = templateDoc.Set("usage.output_tokens", outputTokens)
		if cachedTokens > 0 {
			_ = templateDoc.Set("usage.cache_read_input_tokens", cachedTokens)
		}
		if cacheWriteTokens > 0 {
			_ = templateDoc.Set("usage.cache_creation_input_tokens", cacheWriteTokens)
		}
		setClaudeReasoningUsageDoc(templateDoc, responseData.Get("usage"))
		template = templateDoc.Bytes()

		output = translatorcommon.AppendSSEEventBytes(output, "message_delta", template, 2)
		output = translatorcommon.AppendSSEEventBytes(output, "message_stop", []byte(`{"type":"message_stop"}`), 2)
	case "response.output_item.added":
		itemResult := rootResult.Get("item")
		itemType := itemResult.Get("type").String()
		switch itemType {
		case "message":
			// Each message item streams its own text; a later item's done fallback
			// must not be skipped because an earlier item had deltas.
			output = append(output, finalizeCodexThinkingBlock(params)...)
			output = append(output, stopCodexTextBlock(params)...)
			params.HasTextDelta = false
			params.CommentaryMessageOpen = itemResult.Get("phase").String() == "commentary"
		case "function_call":
			output = append(output, finalizeCodexThinkingBlock(params)...)
			output = append(output, stopCodexTextBlock(params)...)
			params.CommentaryMessageOpen = false

			call := recordCodexFunctionCall(params, rootResult, itemResult)
			updateCodexFunctionCallIdentity(params, call, rootResult, itemResult)
			if call.Name != "" {
				call.EmitInitialEmptyDelta = true
			}
			output = appendCodexFunctionCallQueue(output, params, originalRequestRawJSON)
		case "reasoning":
			output = append(output, stopCodexTextBlock(params)...)
			// A previous reasoning item that never reported output_item.done must not
			// leak its still-open block into this one.
			output = append(output, finalizeCodexThinkingBlock(params)...)
			params.CommentaryMessageOpen = false
			params.ThinkingSummarySeen = false
			// Kept only as a fallback for streams whose output_item.done omits
			// encrypted_content; it is a pre-content snapshot, never the final value.
			params.ThinkingSignature = strings.Clone(itemResult.Get("encrypted_content").String())
		case "web_search_call":
			// Defer server_tool_use until output_item.done carries action/query.
		}
	case "response.output_item.done":
		itemResult := rootResult.Get("item")
		itemType := itemResult.Get("type").String()
		switch itemType {
		case "message":
			commentary := params.CommentaryMessageOpen || itemResult.Get("phase").String() == "commentary"
			defer func() {
				params.CommentaryMessageOpen = false
				params.HasTextDelta = false
			}()
			if params.HasTextDelta {
				if commentary {
					output = append(output, finalizeCodexCommentaryBlock(params)...)
				}
				return [][]byte{output}
			}
			contentResult := itemResult.Get("content")
			if !contentResult.Exists() || !contentResult.IsArray() {
				return [][]byte{output}
			}
			var textBuilder strings.Builder
			contentResult.ForEach(func(_, part ojson.Result) bool {
				switch part.Get("type").String() {
				case "output_text":
					textBuilder.WriteString(part.Get("text").String())
				case "refusal":
					if txt := part.Get("refusal").String(); txt != "" {
						textBuilder.WriteString(txt)
					} else {
						textBuilder.WriteString(part.Get("text").String())
					}
				}
				return true
			})
			text := textBuilder.String()
			if text == "" {
				return [][]byte{output}
			}
			if commentary {
				// Whole on done, nothing streamed: emit it as thinking.
				output = append(output, finalizeCodexThinkingBlock(params)...)
				output = append(output, stopCodexTextBlock(params)...)
				params.CommentaryMessageOpen = true
				output = append(output, startCodexThinkingBlock(params)...)
				output = append(output, appendCodexThinkingDelta(params, text)...)
				output = append(output, finalizeCodexCommentaryBlock(params)...)
				return [][]byte{output}
			}

			output = append(output, finalizeCodexThinkingBlock(params)...)
			output = append(output, startCodexTextBlock(params)...)

			templateDoc := ojson.NewDocString(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":""}}`)
			_ = templateDoc.Set("index", params.BlockIndex)
			_ = templateDoc.Set("delta.text", text)
			template = templateDoc.Bytes()
			output = translatorcommon.AppendSSEEventBytes(output, "content_block_delta", template, 2)

			output = append(output, stopCodexTextBlock(params)...)
		case "function_call":
			output = append(output, finalizeCodexThinkingBlock(params)...)
			output = append(output, stopCodexTextBlock(params)...)
			call := codexFunctionCallForEvent(params, rootResult, itemResult)
			if call == nil {
				call = recordCodexFunctionCall(params, rootResult, itemResult)
			}
			updateCodexFunctionCallIdentity(params, call, rootResult, itemResult)
			updateCodexFunctionCallArguments(call, itemResult.Get("arguments").String(), false)
			call.Done = true
			output = appendCodexFunctionCallQueue(output, params, originalRequestRawJSON)
		case "reasoning":
			output = append(output, stopCodexTextBlock(params)...)
			output = append(output, finalizeCodexCommentaryBlock(params)...)
			params.CommentaryMessageOpen = false
			if signature := itemResult.Get("encrypted_content").String(); signature != "" {
				params.ThinkingSignature = strings.Clone(signature)
			}
			if !params.ThinkingSummarySeen {
				if doneText := extractCodexReasoningItemText(itemResult); doneText != "" {
					output = append(output, startCodexThinkingBlock(params)...)
					output = append(output, appendCodexThinkingDelta(params, doneText)...)
					params.ThinkingSummarySeen = true
				}
			}
			if params.ThinkingSummarySeen {
				output = append(output, finalizeCodexThinkingBlock(params)...)
			} else {
				output = append(output, finalizeCodexSignatureOnlyThinkingBlock(params)...)
			}
			params.ThinkingSignature = ""
			params.ThinkingSummarySeen = false
		case "web_search_call":
			output = appendCodexWebSearchToolResult(output, params, rootResult, itemResult)
		}
	case "response.function_call_arguments.delta":
		call := codexFunctionCallForEvent(params, rootResult, ojson.Result{})
		if call == nil {
			call = recordCodexFunctionCall(params, rootResult, ojson.Result{})
		}
		updateCodexFunctionCallArguments(call, rootResult.Get("delta").String(), true)
		output = appendCodexFunctionCallBufferedArguments(output, params, call)
	case "response.function_call_arguments.done":
		call := codexFunctionCallForEvent(params, rootResult, ojson.Result{})
		if call == nil {
			call = recordCodexFunctionCall(params, rootResult, ojson.Result{})
		}
		updateCodexFunctionCallArguments(call, rootResult.Get("arguments").String(), false)
		output = appendCodexFunctionCallBufferedArguments(output, params, call)
	}

	if len(params.FunctionCallQueue) == 0 {
		output = appendDeferredCodexStreamEvents(output, originalRequestRawJSON, param)
	}
	return [][]byte{output}
}

func shouldDeferCodexStreamEvent(typeStr string, rootResult ojson.Result) bool {
	switch typeStr {
	case "error", "response.completed", "response.incomplete", "response.function_call_arguments.delta", "response.function_call_arguments.done":
		return false
	case "response.output_item.added", "response.output_item.done":
		return rootResult.Get("item.type").String() != "function_call"
	default:
		return true
	}
}

func appendDeferredCodexStreamEvents(output []byte, originalRequestRawJSON []byte, param *any) []byte {
	if param == nil || *param == nil {
		return output
	}
	params := (*param).(*ConvertCodexResponseToClaudeParams)
	if len(params.DeferredStreamEvents) == 0 {
		return output
	}

	events := params.DeferredStreamEvents
	params.DeferredStreamEvents = nil
	for _, event := range events {
		translated := ConvertCodexResponseToClaude(context.Background(), "", originalRequestRawJSON, nil, event, param)
		for _, chunk := range translated {
			output = append(output, chunk...)
		}
	}
	return output
}

func codexStreamErrorToClaudeError(rootResult ojson.Result) []byte {
	errorResult := rootResult.Get("error")
	errType := strings.TrimSpace(errorResult.Get("type").String())
	if errType == "" {
		errType = strings.TrimSpace(rootResult.Get("error_type").String())
	}
	if errType == "" {
		errType = "api_error"
	}

	code := strings.TrimSpace(errorResult.Get("code").String())
	message := strings.TrimSpace(errorResult.Get("message").String())
	if message == "" {
		message = strings.TrimSpace(rootResult.Get("message").String())
	}
	if message == "" {
		switch strings.ToLower(code) {
		case "bio_policy":
			message = "This content was flagged for possible biological risk."
		case "cyber_policy", "cyber_policy_violation":
			message = "This request has been flagged for possible cybersecurity risk."
		case "misalignment_policy_violation":
			message = "This request was blocked due to a misalignment policy violation."
		case "invalid_prompt":
			message = "Invalid request."
		default:
			message = code
		}
	}
	if message == "" {
		message = errType
	}

	switch strings.ToLower(code) {
	case "cyber_policy", "cyber_policy_violation", "bio_policy", "misalignment_policy_violation", "invalid_prompt", "content_policy_violation", "image_content_policy_violation":
		errType = "invalid_request_error"
	default:
		if errType == "invalid_request" {
			errType = "invalid_request_error"
		}
	}

	outDoc := ojson.NewDocString(`{"type":"error","error":{"type":"api_error","message":""}}`)
	_ = outDoc.Set("error.type", errType)
	_ = outDoc.Set("error.message", message)
	return translatorcommon.AppendSSEEventBytes(nil, "error", outDoc.Bytes(), 2)
}

// ConvertCodexResponseToClaudeNonStream converts a non-streaming Codex response to a non-streaming Claude Code response.
// This function processes the complete Codex response and transforms it into a single Claude Code-compatible
// JSON response. It handles message content, tool calls, reasoning content, and usage metadata, combining all
// the information into a single response that matches the Claude Code API format.
func ConvertCodexResponseToClaudeNonStream(ctx context.Context, _ string, originalRequestRawJSON, _ []byte, rawJSON []byte, _ *any) []byte {
	revNames := buildReverseMapFromClaudeOriginalShortToOriginal(originalRequestRawJSON)

	rootResult := util.ParseGJSONBytesNoCopy(rawJSON)
	typeStr := rootResult.Get("type").String()
	if typeStr != "response.completed" && typeStr != "response.incomplete" {
		return []byte{}
	}

	responseData := rootResult.Get("response")
	if !responseData.Exists() {
		return []byte{}
	}

	outDoc := ojson.NewDocString(`{"id":"","type":"message","role":"assistant","model":"","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":0,"output_tokens":0}}`)
	_ = outDoc.Set("id", responseData.Get("id").String())
	_ = outDoc.Set("model", responseData.Get("model").String())
	inputTokens, outputTokens, cachedTokens, cacheWriteTokens := extractResponsesUsage(responseData.Get("usage"))
	_ = outDoc.Set("usage.input_tokens", inputTokens)
	_ = outDoc.Set("usage.output_tokens", outputTokens)
	if cachedTokens > 0 {
		_ = outDoc.Set("usage.cache_read_input_tokens", cachedTokens)
	}
	if cacheWriteTokens > 0 {
		_ = outDoc.Set("usage.cache_creation_input_tokens", cacheWriteTokens)
	}
	setClaudeReasoningUsageDoc(outDoc, responseData.Get("usage"))

	hasToolCall := false
	webSearchSeen := make(map[string]struct{})
	var contentBlocks [][]byte

	if output := responseData.Get("output"); output.Exists() && output.IsArray() {
		output.ForEach(func(_, item ojson.Result) bool {
			switch item.Get("type").String() {
			case "reasoning":
				thinkingText := extractCodexReasoningItemText(item)
				signature := item.Get("encrypted_content").String()
				if thinkingText != "" || signature != "" {
					blockDoc := ojson.NewDocString(`{"type":"thinking","thinking":""}`)
					_ = blockDoc.Set("thinking", thinkingText)
					if signature != "" {
						_ = blockDoc.Set("signature", signature)
					}
					contentBlocks = append(contentBlocks, blockDoc.Bytes())
				}
			case "message":
				// A "commentary" phase message is the model's preamble, not its answer:
				// relay it as thinking so text consumers see the final_answer alone.
				blockType := "text"
				if item.Get("phase").String() == "commentary" {
					blockType = "thinking"
				}
				if content := item.Get("content"); content.Exists() {
					if content.IsArray() {
						content.ForEach(func(_, part ojson.Result) bool {
							partType := part.Get("type").String()
							if partType != "output_text" && partType != "refusal" {
								return true
							}
							text := part.Get("text").String()
							if partType == "refusal" {
								if refusal := part.Get("refusal").String(); refusal != "" {
									text = refusal
								}
							}
							if text != "" {
								contentBlocks = append(contentBlocks, codexMessageTextBlock(blockType, text))
								if blockType == "thinking" && translatorcommon.VisibleCodexCommentary(ctx) {
									contentBlocks = append(contentBlocks, codexMessageTextBlock("text", text))
								}
							}
							return true
						})
					} else {
						text := content.String()
						if text != "" {
							contentBlocks = append(contentBlocks, codexMessageTextBlock(blockType, text))
							if blockType == "thinking" && translatorcommon.VisibleCodexCommentary(ctx) {
								contentBlocks = append(contentBlocks, codexMessageTextBlock("text", text))
							}
						}
					}
				}
			case "web_search_call":
				contentBlocks = appendCodexWebSearchNonStreamBlocks(contentBlocks, item, webSearchSeen)
			case "function_call":
				hasToolCall = true
				name := item.Get("name").String()
				if original, ok := revNames[name]; ok {
					name = original
				}

				toolBlockDoc := ojson.NewDocString(`{"type":"tool_use","id":"","name":"","input":{}}`)
				_ = toolBlockDoc.Set("id", shortenCodexCallIDIfNeeded(util.SanitizeClaudeToolID(item.Get("call_id").String())))
				_ = toolBlockDoc.Set("name", name)
				inputRaw := "{}"
				if argsStr := item.Get("arguments").String(); argsStr != "" && ojson.Valid(argsStr) {
					argsJSON := ojson.Parse(argsStr)
					if argsJSON.IsObject() {
						inputRaw = argsJSON.Raw
					}
				}
				_ = toolBlockDoc.SetRawBytes("input", []byte(inputRaw))
				contentBlocks = append(contentBlocks, toolBlockDoc.Bytes())
			}
			return true
		})
	}

	if len(contentBlocks) > 0 {
		translatorcommon.SetRawArrayItemsDoc(outDoc, "content", contentBlocks)
	}

	_ = outDoc.Set("stop_reason", mapCodexStopReasonToClaude(codexStopReason(responseData), hasToolCall))
	setClaudeStopSequenceDoc(outDoc, "stop_sequence", responseData)

	return outDoc.Bytes()
}

func codexStopReason(responseData ojson.Result) string {
	if stopReason := responseData.Get("stop_reason"); stopReason.Exists() && stopReason.String() != "" {
		if stopReason.String() == "stop" && codexStopSequence(responseData).String() != "" {
			return "stop_sequence"
		}
		return stopReason.String()
	}
	if reason := responseData.Get("incomplete_details.reason"); reason.Exists() && reason.String() != "" {
		return reason.String()
	}
	if codexStopSequence(responseData).String() != "" {
		return "stop_sequence"
	}
	return ""
}

func mapCodexStopReasonToClaude(stopReason string, hasToolCall bool) string {
	if hasToolCall {
		return "tool_use"
	}

	switch stopReason {
	case "", "stop", "completed":
		return "end_turn"
	case "max_tokens", "max_output_tokens":
		return "max_tokens"
	case "tool_use", "tool_calls", "function_call":
		return "end_turn"
	case "end_turn", "stop_sequence", "pause_turn", "refusal", "model_context_window_exceeded":
		return stopReason
	case "content_filter":
		return "refusal"
	default:
		return "end_turn"
	}
}

func codexStopSequence(responseData ojson.Result) ojson.Result {
	return responseData.Get("stop_sequence")
}

func setClaudeStopSequenceDoc(doc *ojson.Doc, path string, responseData ojson.Result) {
	if stopSequence := codexStopSequence(responseData); stopSequence.Exists() && stopSequence.String() != "" {
		_ = doc.SetRawBytes(path, []byte(stopSequence.Raw))
	}
}

func codexFunctionCallID(itemResult ojson.Result) string {
	return itemResult.Get("call_id").String()
}

func codexFunctionCallKeys(rootResult, itemResult ojson.Result) []string {
	keys := make([]string, 0, 5)
	if outputIndex := rootResult.Get("output_index"); outputIndex.Exists() {
		keys = appendUniqueCodexFunctionCallKey(keys, "output:"+outputIndex.Raw)
	}
	if callID := codexFunctionCallID(itemResult); callID != "" {
		keys = appendUniqueCodexFunctionCallKey(keys, "call:"+callID)
	}
	if callID := rootResult.Get("call_id").String(); callID != "" {
		keys = appendUniqueCodexFunctionCallKey(keys, "call:"+callID)
	}
	if itemID := itemResult.Get("id").String(); itemID != "" {
		keys = appendUniqueCodexFunctionCallKey(keys, "item:"+itemID)
	}
	if itemID := rootResult.Get("item_id").String(); itemID != "" {
		keys = appendUniqueCodexFunctionCallKey(keys, "item:"+itemID)
	}
	return keys
}

func appendUniqueCodexFunctionCallKey(keys []string, key string) []string {
	if key == "" {
		return keys
	}
	for _, existing := range keys {
		if existing == key {
			return keys
		}
	}
	return append(keys, strings.Clone(key))
}

func codexFunctionCallForKeys(params *ConvertCodexResponseToClaudeParams, keys []string) *codexFunctionCallStream {
	if params == nil || params.FunctionCalls == nil {
		return nil
	}
	for _, key := range keys {
		if call := params.FunctionCalls[key]; call != nil {
			return call
		}
	}
	return nil
}

func codexFunctionCallForEvent(params *ConvertCodexResponseToClaudeParams, rootResult, itemResult ojson.Result) *codexFunctionCallStream {
	keys := codexFunctionCallKeys(rootResult, itemResult)
	if len(keys) > 0 {
		return codexFunctionCallForKeys(params, keys)
	}
	if params == nil {
		return nil
	}
	return params.LastFunctionCall
}

func recordCodexFunctionCall(params *ConvertCodexResponseToClaudeParams, rootResult, itemResult ojson.Result) *codexFunctionCallStream {
	keys := codexFunctionCallKeys(rootResult, itemResult)
	call := codexFunctionCallForKeys(params, keys)
	if call == nil {
		call = &codexFunctionCallStream{BlockIndex: -1}
		params.FunctionCallQueue = append(params.FunctionCallQueue, call)
	}
	addCodexFunctionCallAliases(params, call, keys)
	params.LastFunctionCall = call
	return call
}

func addCodexFunctionCallAliases(params *ConvertCodexResponseToClaudeParams, call *codexFunctionCallStream, keys []string) {
	if params == nil || call == nil {
		return
	}
	if params.FunctionCalls == nil {
		params.FunctionCalls = map[string]*codexFunctionCallStream{}
	}
	for _, key := range keys {
		params.FunctionCalls[key] = call
	}
}

func updateCodexFunctionCallIdentity(params *ConvertCodexResponseToClaudeParams, call *codexFunctionCallStream, rootResult, itemResult ojson.Result) {
	if call == nil {
		return
	}
	if callID := codexFunctionCallID(itemResult); callID != "" {
		call.CallID = strings.Clone(callID)
	}
	if name := itemResult.Get("name").String(); name != "" {
		call.Name = strings.Clone(name)
	}
	addCodexFunctionCallAliases(params, call, codexFunctionCallKeys(rootResult, itemResult))
}

func updateCodexFunctionCallArguments(call *codexFunctionCallStream, arguments string, delta bool) {
	if call == nil || arguments == "" {
		return
	}
	if delta {
		_, _ = call.Arguments.WriteString(arguments)
		call.HasReceivedArgumentsDelta = true
		return
	}
	if !call.HasReceivedArgumentsDelta {
		call.Arguments.Reset()
		_, _ = call.Arguments.WriteString(arguments)
		return
	}
	if strings.HasPrefix(arguments, call.Arguments.String()) {
		call.Arguments.Reset()
		_, _ = call.Arguments.WriteString(arguments)
	}
}

func appendCodexFunctionCallStart(output []byte, params *ConvertCodexResponseToClaudeParams, originalRequestRawJSON []byte, callID, name string, blockIndex int) []byte {
	templateDoc := ojson.NewDocString(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"","name":"","input":{}}}`)
	_ = templateDoc.Set("index", blockIndex)
	_ = templateDoc.Set("content_block.id", shortenCodexCallIDIfNeeded(util.SanitizeClaudeToolID(callID)))
	_ = templateDoc.Set("content_block.name", params.resolveToolUseName(originalRequestRawJSON, name))
	return translatorcommon.AppendSSEEventBytes(output, "content_block_start", templateDoc.Bytes(), 2)
}

func appendCodexFunctionCallArgumentDelta(output []byte, partialJSON string, blockIndex int) []byte {
	templateDoc := ojson.NewDocString(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":""}}`)
	_ = templateDoc.Set("index", blockIndex)
	_ = templateDoc.Set("delta.partial_json", partialJSON)
	return translatorcommon.AppendSSEEventBytes(output, "content_block_delta", templateDoc.Bytes(), 2)
}

func appendCodexFunctionCallStop(output []byte, blockIndex int) []byte {
	template := []byte(`{"type":"content_block_stop","index":0}`)
	template, _ = ojson.SetBytes(template, "index", blockIndex)
	return translatorcommon.AppendSSEEventBytes(output, "content_block_stop", template, 2)
}

func appendCodexFunctionCallBufferedArguments(output []byte, params *ConvertCodexResponseToClaudeParams, call *codexFunctionCallStream) []byte {
	if params == nil || call == nil || params.ActiveFunctionCall != call || !call.Started || call.Closed {
		return output
	}
	if call.EmittedArgumentsLength >= call.Arguments.Len() {
		return output
	}

	accumulated := call.Arguments.String()
	output = appendCodexFunctionCallArgumentDelta(output, accumulated[call.EmittedArgumentsLength:], call.BlockIndex)
	call.EmittedArgumentsLength = len(accumulated)
	return output
}

func appendCodexFunctionCallQueue(output []byte, params *ConvertCodexResponseToClaudeParams, originalRequestRawJSON []byte) []byte {
	if params == nil {
		return output
	}

	for {
		if active := params.ActiveFunctionCall; active != nil {
			output = appendCodexFunctionCallBufferedArguments(output, params, active)
			if !active.Done {
				return output
			}
			output = appendCodexFunctionCallStop(output, active.BlockIndex)
			if params.BlockIndex <= active.BlockIndex {
				params.BlockIndex = active.BlockIndex + 1
			}
			active.Closed = true
			params.ActiveFunctionCall = nil
			removeCodexFunctionCallFromQueue(params, active)
		}

		for len(params.FunctionCallQueue) > 0 && params.FunctionCallQueue[0].Closed {
			params.FunctionCallQueue = params.FunctionCallQueue[1:]
		}
		if len(params.FunctionCallQueue) == 0 {
			return output
		}

		call := params.FunctionCallQueue[0]
		if call.Name == "" {
			return output
		}

		call.BlockIndex = params.BlockIndex
		output = appendCodexFunctionCallStart(output, params, originalRequestRawJSON, call.CallID, call.Name, call.BlockIndex)
		if call.EmitInitialEmptyDelta {
			output = appendCodexFunctionCallArgumentDelta(output, "", call.BlockIndex)
		}
		call.Started = true
		params.ActiveFunctionCall = call
		params.HasEmittedToolUse = true
		output = appendCodexFunctionCallBufferedArguments(output, params, call)
	}
}

func removeCodexFunctionCallFromQueue(params *ConvertCodexResponseToClaudeParams, call *codexFunctionCallStream) {
	if params == nil || call == nil {
		return
	}
	for index, queued := range params.FunctionCallQueue {
		if queued != call {
			continue
		}
		params.FunctionCallQueue = append(params.FunctionCallQueue[:index], params.FunctionCallQueue[index+1:]...)
		return
	}
}

func appendCodexFunctionCallsFromTerminal(output []byte, params *ConvertCodexResponseToClaudeParams, originalRequestRawJSON []byte, responseData ojson.Result) []byte {
	if params == nil {
		return output
	}

	responseData.Get("output").ForEach(func(index, item ojson.Result) bool {
		if item.Get("type").String() != "function_call" {
			return true
		}

		keys := codexFunctionCallKeys(ojson.Result{}, item)
		if itemOutputIndex := item.Get("output_index"); itemOutputIndex.Exists() {
			keys = appendUniqueCodexFunctionCallKey(keys, "output:"+itemOutputIndex.Raw)
		}
		if index.Exists() {
			keys = appendUniqueCodexFunctionCallKey(keys, "output:"+index.String())
		}
		call := codexFunctionCallForKeys(params, keys)
		if call == nil {
			call = &codexFunctionCallStream{BlockIndex: -1}
			params.FunctionCallQueue = append(params.FunctionCallQueue, call)
		}
		addCodexFunctionCallAliases(params, call, keys)
		updateCodexFunctionCallIdentity(params, call, ojson.Result{}, item)
		updateCodexFunctionCallArguments(call, item.Get("arguments").String(), false)
		call.Done = true
		return true
	})

	queuedCalls := params.FunctionCallQueue[:0]
	for _, call := range params.FunctionCallQueue {
		if call.Closed {
			continue
		}
		if call.Name == "" {
			call.Closed = true
			continue
		}
		call.Done = true
		queuedCalls = append(queuedCalls, call)
	}
	params.FunctionCallQueue = queuedCalls
	output = appendCodexFunctionCallQueue(output, params, originalRequestRawJSON)

	clearCodexFunctionCalls(params)
	return output
}

func clearCodexFunctionCalls(params *ConvertCodexResponseToClaudeParams) {
	if params == nil {
		return
	}
	clear(params.FunctionCalls)
	params.FunctionCallQueue = nil
	params.ActiveFunctionCall = nil
	params.LastFunctionCall = nil
}

// resolveToolUseName restores the client-declared tool name using the reverse
// map cached on first use for this stream.
func (p *ConvertCodexResponseToClaudeParams) resolveToolUseName(originalRequestRawJSON []byte, name string) string {
	if p == nil {
		return resolveCodexClaudeToolUseName(originalRequestRawJSON, name)
	}
	if !p.ToolNamesResolved {
		p.ShortToOriginalToolNames = buildReverseMapFromClaudeOriginalShortToOriginal(originalRequestRawJSON)
		p.ToolNamesResolved = true
	}
	if orig, ok := p.ShortToOriginalToolNames[name]; ok {
		return orig
	}
	return name
}

func resolveCodexClaudeToolUseName(originalRequestRawJSON []byte, name string) string {
	rev := buildReverseMapFromClaudeOriginalShortToOriginal(originalRequestRawJSON)
	if orig, ok := rev[name]; ok {
		return orig
	}
	return name
}

func extractResponsesUsage(usage ojson.Result) (int64, int64, int64, int64) {
	if !usage.Exists() || usage.Type == ojson.Null {
		return 0, 0, 0, 0
	}

	inputTokens := usage.Get("input_tokens").Int()
	outputTokens := usage.Get("output_tokens").Int()
	cachedTokens := usage.Get("input_tokens_details.cached_tokens").Int()
	cacheWriteTokens := usage.Get("input_tokens_details.cache_write_tokens").Int()
	if cacheWriteTokens <= 0 {
		cacheWriteTokens = usage.Get("input_tokens_details.cache_creation_tokens").Int()
	}

	deductTokens := int64(0)
	if cachedTokens > 0 {
		deductTokens += cachedTokens
	}
	if cacheWriteTokens > 0 {
		if math.MaxInt64-deductTokens < cacheWriteTokens {
			deductTokens = math.MaxInt64
		} else {
			deductTokens += cacheWriteTokens
		}
	}

	if deductTokens > 0 {
		if inputTokens >= deductTokens {
			inputTokens -= deductTokens
		} else {
			inputTokens = 0
		}
	}
	if inputTokens < 0 {
		inputTokens = 0
	}

	return inputTokens, outputTokens, cachedTokens, cacheWriteTokens
}

func setClaudeReasoningUsageDoc(doc *ojson.Doc, usage ojson.Result) {
	detail := usage.Get("output_tokens_details.reasoning_tokens")
	if !detail.Exists() || detail.Type != ojson.Number {
		return
	}
	if strings.HasPrefix(detail.Raw, "-") || detail.Num < 0 {
		return
	}
	outputTokens := max(int64(0), usage.Get("output_tokens").Int())
	var tokens int64
	if detail.Num >= float64(outputTokens) {
		tokens = outputTokens
	} else {
		tokens = detail.Int()
	}
	_ = doc.Set("usage.output_tokens_details.thinking_tokens", tokens)
}

// buildReverseMapFromClaudeOriginalShortToOriginal builds a map[short]original from original Claude request tools.
func buildReverseMapFromClaudeOriginalShortToOriginal(original []byte) map[string]string {
	rev := map[string]string{}
	m := buildReverseMapFromClaudeOriginalToShort(original)
	for orig, short := range m {
		rev[short] = orig
	}
	return rev
}

func ClaudeTokenCount(_ context.Context, count int64) []byte {
	return translatorcommon.ClaudeInputTokensJSON(count)
}

func startCodexTextBlock(params *ConvertCodexResponseToClaudeParams) []byte {
	if params.TextBlockOpen {
		return nil
	}

	template := []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	template, _ = ojson.SetBytes(template, "index", params.BlockIndex)
	params.TextBlockOpen = true

	return translatorcommon.AppendSSEEventBytes(nil, "content_block_start", template, 2)
}

// finalizeCodexCommentaryBlock closes the thinking block that carries a commentary
// message. A reasoning item's encrypted_content never belongs to it, so the
// internal commentary marker is emitted as the block signature instead of any
// pending reasoning signature.
func finalizeCodexCommentaryBlock(params *ConvertCodexResponseToClaudeParams) []byte {
	if !params.CommentaryMessageOpen || !params.ThinkingBlockOpen {
		return nil
	}
	return finalizeCodexThinkingBlock(params)
}

// codexMessageTextBlock builds a non-stream content block: {"type":"text","text":...}
// or, for a commentary message, {"type":"thinking","thinking":...} carrying the
// internal commentary marker in its signature field.
func codexMessageTextBlock(blockType, text string) []byte {
	if blockType == "thinking" {
		blockDoc := ojson.NewDocString(`{"type":"thinking","thinking":"","signature":""}`)
		_ = blockDoc.Set("thinking", text)
		_ = blockDoc.Set("signature", codexCommentarySignatureMarker)
		return blockDoc.Bytes()
	}
	block := []byte(`{"type":"text","text":""}`)
	block, _ = ojson.SetBytes(block, "text", text)
	return block
}

func stopCodexTextBlock(params *ConvertCodexResponseToClaudeParams) []byte {
	if !params.TextBlockOpen {
		return nil
	}

	template := []byte(`{"type":"content_block_stop","index":0}`)
	template, _ = ojson.SetBytes(template, "index", params.BlockIndex)
	params.TextBlockOpen = false
	params.BlockIndex++

	return translatorcommon.AppendSSEEventBytes(nil, "content_block_stop", template, 2)
}

func extractCodexReasoningItemText(item ojson.Result) string {
	thinkingBuilder := strings.Builder{}
	if summary := item.Get("summary"); summary.Exists() {
		if summary.IsArray() {
			summary.ForEach(func(_, part ojson.Result) bool {
				if txt := part.Get("text"); txt.Exists() {
					thinkingBuilder.WriteString(txt.String())
				} else {
					thinkingBuilder.WriteString(part.String())
				}
				return true
			})
		} else {
			thinkingBuilder.WriteString(summary.String())
		}
	}
	if thinkingBuilder.Len() == 0 {
		if content := item.Get("content"); content.Exists() {
			if content.IsArray() {
				content.ForEach(func(_, part ojson.Result) bool {
					if txt := part.Get("text"); txt.Exists() {
						thinkingBuilder.WriteString(txt.String())
					} else {
						thinkingBuilder.WriteString(part.String())
					}
					return true
				})
			} else {
				thinkingBuilder.WriteString(content.String())
			}
		}
	}
	return thinkingBuilder.String()
}

func startCodexThinkingBlock(params *ConvertCodexResponseToClaudeParams) []byte {
	if params.ThinkingBlockOpen {
		return nil
	}

	template := []byte(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`)
	template, _ = ojson.SetBytes(template, "index", params.BlockIndex)
	params.ThinkingBlockOpen = true

	return translatorcommon.AppendSSEEventBytes(nil, "content_block_start", template, 2)
}

// appendCodexThinkingDelta emits a thinking_delta for the currently open thinking block.
func appendCodexThinkingDelta(params *ConvertCodexResponseToClaudeParams, text string) []byte {
	if text == "" {
		return nil
	}
	if params.CommentaryMessageOpen && params.VisiblePublicCommentary {
		params.PublicCommentaryText.WriteString(text)
	}

	templateDoc := ojson.NewDocString(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":""}}`)
	_ = templateDoc.Set("index", params.BlockIndex)
	_ = templateDoc.Set("delta.thinking", text)

	return translatorcommon.AppendSSEEventBytes(nil, "content_block_delta", templateDoc.Bytes(), 2)
}

func finalizeCodexSignatureOnlyThinkingBlock(params *ConvertCodexResponseToClaudeParams) []byte {
	if params.ThinkingSignature == "" {
		return nil
	}

	output := startCodexThinkingBlock(params)
	output = append(output, finalizeCodexThinkingBlock(params)...)
	return output
}

func finalizeCodexThinkingBlock(params *ConvertCodexResponseToClaudeParams) []byte {
	if !params.ThinkingBlockOpen {
		return nil
	}

	output := make([]byte, 0, 256)
	signatureToEmit := ""
	if params.CommentaryMessageOpen {
		signatureToEmit = codexCommentarySignatureMarker
	} else if params.ThinkingSignature != "" {
		signatureToEmit = params.ThinkingSignature
		params.ThinkingSignature = ""
	}
	if signatureToEmit != "" {
		signatureDeltaDoc := ojson.NewDocString(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":""}}`)
		_ = signatureDeltaDoc.Set("index", params.BlockIndex)
		_ = signatureDeltaDoc.Set("delta.signature", signatureToEmit)
		output = translatorcommon.AppendSSEEventBytes(output, "content_block_delta", signatureDeltaDoc.Bytes(), 2)
	}

	contentBlockStop := []byte(`{"type":"content_block_stop","index":0}`)
	contentBlockStop, _ = ojson.SetBytes(contentBlockStop, "index", params.BlockIndex)
	output = translatorcommon.AppendSSEEventBytes(output, "content_block_stop", contentBlockStop, 2)

	params.BlockIndex++
	params.ThinkingBlockOpen = false
	// Preserve the phase marker for lossless replay and mirror public commentary
	// into visible text. Genuine reasoning is never mirrored.
	if signatureToEmit == codexCommentarySignatureMarker && params.PublicCommentaryText.Len() > 0 {
		text := params.PublicCommentaryText.String()
		params.PublicCommentaryText.Reset()
		output = append(output, startCodexTextBlock(params)...)
		deltaDoc := ojson.NewDocString(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":""}}`)
		_ = deltaDoc.Set("index", params.BlockIndex)
		_ = deltaDoc.Set("delta.text", text)
		output = translatorcommon.AppendSSEEventBytes(output, "content_block_delta", deltaDoc.Bytes(), 2)
		output = append(output, stopCodexTextBlock(params)...)
	} else {
		params.PublicCommentaryText.Reset()
	}

	return output
}

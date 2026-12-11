// Package openai provides response translation functionality for Gemini to OpenAI API compatibility.
// This package handles the conversion of Gemini API responses into OpenAI Chat Completions-compatible
// JSON format, transforming streaming events and non-streaming responses into the format
// expected by OpenAI API clients. It supports both streaming and non-streaming modes,
// handling text content, tool calls, reasoning content, and usage metadata appropriately.
package chat_completions

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/ojson"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	geminicommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/gemini/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

// convertGeminiResponseToOpenAIChatParams holds parameters for response conversion.
type convertGeminiResponseToOpenAIChatParams struct {
	UnixTimestamp int64
	// FunctionIndex tracks tool call indices per candidate index to support multiple candidates.
	FunctionIndex map[int]int
	// ImageIndex tracks emitted image indices per candidate index across streaming chunks.
	ImageIndex               map[int]int
	SawToolCall              map[int]bool
	SawFinishReason          map[int]bool
	UpstreamFinishReason     map[int]string
	ModelVersion             string
	ResponseID               string
	PendingUsageMetadata     []byte
	SanitizedNameMap         map[string]string
	SanitizedNameMapResolved bool
	ActiveToolCall           map[int]*translatorcommon.VertexStreamingToolCall
	HasIncompleteToolCall    map[int]bool
	LastToolCallIndex        map[int]int
}

// functionCallIDCounter provides a process-wide unique counter for function call identifiers.
var functionCallIDCounter uint64

func geminiOpenAIToolThoughtSignature(raw string) string {
	signature := strings.TrimSpace(raw)
	if sigcompat.IsGeminiThoughtSignatureBypass(sigcompat.SignaturePayloadWithoutProviderPrefix(signature)) {
		return ""
	}
	return signature
}

// geminiOpenAISanitizedToolNameMap builds the sanitized-name -> original-name map
// matching the effective function tool declarations emitted by ConvertOpenAIRequestToGemini
// (including tool_choice.allowed_tools filtering and collision exclusion), while also
// accepting legacy top-level tool declarations without a type field.
func geminiOpenAISanitizedToolNameMap(rawJSON []byte) map[string]string {
	if len(rawJSON) == 0 || !ojson.ValidBytes(rawJSON) {
		return nil
	}
	tools := ojson.GetBytesNoCopy(rawJSON, "tools")
	if !tools.IsArray() {
		return nil
	}

	allowedToolNames, isAllowedTools, _ := parseGeminiOpenAIAllowedTools(rawJSON)
	sanitizedToOriginal := make(map[string]string)
	collided := make(map[string]bool)

	recordName := func(originalName string) {
		if originalName == "" {
			return
		}
		if isAllowedTools {
			if _, ok := allowedToolNames[originalName]; !ok {
				return
			}
		}
		sanitizedName := util.SanitizeFunctionName(originalName)
		if sanitizedName == "" {
			return
		}
		if existing, exists := sanitizedToOriginal[sanitizedName]; exists {
			if existing != originalName {
				collided[sanitizedName] = true
			}
			return
		}
		sanitizedToOriginal[strings.Clone(sanitizedName)] = strings.Clone(originalName)
	}

	tools.ForEach(func(_, t ojson.Result) bool {
		toolType := t.Get("type").String()
		if toolType == "function" {
			if fn := t.Get("function"); fn.Exists() && fn.IsObject() {
				recordName(fn.Get("name").String())
			}
			return true
		}
		if toolType == "" {
			if name := strings.TrimSpace(t.Get("name").String()); name != "" {
				recordName(name)
			}
		}
		return true
	})

	var out map[string]string
	for sanitizedName, originalName := range sanitizedToOriginal {
		if collided[sanitizedName] || sanitizedName == originalName {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[sanitizedName] = originalName
	}
	return out
}

// ConvertGeminiResponseToOpenAI translates a single chunk of a streaming response from the
// Gemini API format to the OpenAI Chat Completions streaming format.
// It processes various Gemini event types and transforms them into OpenAI-compatible JSON responses.
// The function handles text content, tool calls, reasoning content, and usage metadata, outputting
// responses that match the OpenAI API format. It supports incremental updates for streaming responses.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response (unused in current implementation)
//   - rawJSON: The raw JSON response from the Gemini API
//   - param: A pointer to a parameter object for maintaining state between calls
//
// Returns:
//   - [][]byte: A slice of OpenAI-compatible JSON responses
func ConvertGeminiResponseToOpenAI(_ context.Context, _ string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	// Initialize parameters if nil.
	if *param == nil {
		*param = &convertGeminiResponseToOpenAIChatParams{
			UnixTimestamp:            0,
			FunctionIndex:            make(map[int]int),
			ImageIndex:               make(map[int]int),
			SawToolCall:              make(map[int]bool),
			SawFinishReason:          make(map[int]bool),
			UpstreamFinishReason:     make(map[int]string),
			SanitizedNameMap:         geminiOpenAISanitizedToolNameMap(originalRequestRawJSON),
			SanitizedNameMapResolved: true,
		}
	}

	// Ensure the Map is initialized (handling cases where param might be reused from older context).
	p := (*param).(*convertGeminiResponseToOpenAIChatParams)
	if p.FunctionIndex == nil {
		p.FunctionIndex = make(map[int]int)
	}
	if p.ImageIndex == nil {
		p.ImageIndex = make(map[int]int)
	}
	if p.SawToolCall == nil {
		p.SawToolCall = make(map[int]bool)
	}
	if p.SawFinishReason == nil {
		p.SawFinishReason = make(map[int]bool)
	}
	if p.UpstreamFinishReason == nil {
		p.UpstreamFinishReason = make(map[int]string)
	}
	if p.ActiveToolCall == nil {
		p.ActiveToolCall = make(map[int]*translatorcommon.VertexStreamingToolCall)
	}
	if p.HasIncompleteToolCall == nil {
		p.HasIncompleteToolCall = make(map[int]bool)
	}
	if p.LastToolCallIndex == nil {
		p.LastToolCallIndex = make(map[int]int)
	}
	if !p.SanitizedNameMapResolved {
		if p.SanitizedNameMap == nil {
			p.SanitizedNameMap = geminiOpenAISanitizedToolNameMap(originalRequestRawJSON)
		}
		p.SanitizedNameMapResolved = true
	}

	if bytes.HasPrefix(rawJSON, []byte("data:")) {
		rawJSON = bytes.TrimSpace(rawJSON[5:])
	}

	if bytes.Equal(rawJSON, []byte("[DONE]")) {
		var indices []int
		for idx, reason := range p.UpstreamFinishReason {
			if reason != "" && !p.SawFinishReason[idx] && p.ActiveToolCall[idx] == nil && !p.HasIncompleteToolCall[idx] {
				indices = append(indices, idx)
			}
		}
		if len(indices) == 0 {
			return [][]byte{}
		}
		sort.Ints(indices)
		var doneChunks [][]byte
		for _, idx := range indices {
			p.SawFinishReason[idx] = true
			finishReason, nativeFinishReason := resolveGeminiOpenAIFinishReason(p.UpstreamFinishReason[idx], p.SawToolCall[idx])
			var pendingUsage ojson.Result
			if len(p.PendingUsageMetadata) > 0 {
				pendingUsage = util.ParseGJSONBytesNoCopy(p.PendingUsageMetadata)
			}
			terminalDoc := buildGeminiOpenAITerminalChunkDoc(p, idx, finishReason, nativeFinishReason, pendingUsage)
			doneChunks = append(doneChunks, terminalDoc.Bytes())
		}
		return doneChunks
	}

	// Initialize the OpenAI SSE base template.
	// We use a base template and clone it for each candidate to support multiple candidates.
	baseDoc := ojson.NewDocString(`{"id":"","object":"chat.completion.chunk","created":12345,"model":"model","choices":[{"index":0,"delta":{"role":null,"content":null,"reasoning_content":null,"tool_calls":null},"finish_reason":null,"native_finish_reason":null}]}`)

	// Extract and set the model version.
	if modelVersionResult := ojson.GetBytesNoCopy(rawJSON, "modelVersion"); modelVersionResult.Exists() {
		p.ModelVersion = strings.Clone(modelVersionResult.String())
		_ = baseDoc.Set("model", p.ModelVersion)
	} else if p.ModelVersion != "" {
		_ = baseDoc.Set("model", p.ModelVersion)
	}

	// Extract and set the creation timestamp.
	if createTimeResult := ojson.GetBytesNoCopy(rawJSON, "createTime"); createTimeResult.Exists() {
		t, err := time.Parse(time.RFC3339Nano, createTimeResult.String())
		if err == nil {
			p.UnixTimestamp = t.Unix()
		}
		_ = baseDoc.Set("created", p.UnixTimestamp)
	} else {
		_ = baseDoc.Set("created", p.UnixTimestamp)
	}

	// Extract and set the response ID.
	if responseIDResult := ojson.GetBytesNoCopy(rawJSON, "responseId"); responseIDResult.Exists() {
		p.ResponseID = strings.Clone(responseIDResult.String())
		_ = baseDoc.Set("id", p.ResponseID)
	} else if p.ResponseID != "" {
		_ = baseDoc.Set("id", p.ResponseID)
	}

	// Extract usage metadata (token counts). Apply it per emitted chunk below so
	// split terminal frames attach usage only to the final chunk.
	usageResult := ojson.GetBytesNoCopy(rawJSON, "usageMetadata")
	usageExists := usageResult.Exists()
	if usageExists {
		p.PendingUsageMetadata = nil
	} else if pendingUsage := ojson.GetBytesNoCopy(rawJSON, "cpaUsageMetadata"); pendingUsage.Exists() {
		p.PendingUsageMetadata = append(p.PendingUsageMetadata[:0], pendingUsage.Raw...)
	}

	baseTemplate := baseDoc.Bytes()

	var responseStrings [][]byte
	candidates := ojson.GetBytesNoCopy(rawJSON, "candidates")

	// Iterate over all candidates to support candidate_count > 1.
	if candidates.IsArray() {
		candidates.ForEach(func(_, candidate ojson.Result) bool {
			// Create a Doc from baseTemplate for the current candidate.
			templateDoc := ojson.NewDoc(baseTemplate)

			// Set the specific index for this candidate.
			candidateIndex := int(candidate.Get("index").Int())
			_ = templateDoc.Set("choices.0.index", candidateIndex)

			if finishReasonResult := candidate.Get("finishReason"); finishReasonResult.Type == ojson.String {
				if reason := strings.TrimSpace(finishReasonResult.String()); reason != "" {
					p.UpstreamFinishReason[candidateIndex] = strings.Clone(strings.ToUpper(reason))
				}
			}

			partsResult := candidate.Get("content.parts")
			assistantRoleSet := false
			sawNoopFunctionCall := false
			toolCallsInitialized := false
			imagesCount := 0
			hasNonEmptyDelta := false
			setAssistantRole := func() {
				if assistantRoleSet {
					return
				}
				_ = templateDoc.Set("choices.0.delta.role", "assistant")
				assistantRoleSet = true
			}
			ensureToolCallsArray := func() {
				if !toolCallsInitialized {
					_ = templateDoc.SetRaw("choices.0.delta.tool_calls", `[]`)
					toolCallsInitialized = true
				}
			}

			appendToolSignature := func(signature string) {
				index, exists := p.LastToolCallIndex[candidateIndex]
				if signature == "" || !exists {
					return
				}
				ensureToolCallsArray()
				fcDoc := ojson.NewDocString(`{"index":0}`)
				_ = fcDoc.Set("index", index)
				_ = fcDoc.Set("extra_content.google.thought_signature", signature)
				setAssistantRole()
				_ = templateDoc.SetRawBytes("choices.0.delta.tool_calls.-1", fcDoc.Bytes())
			}

			if partsResult.IsArray() {
				partResults := partsResult.Array()
				var textContent strings.Builder
				var reasoningContent strings.Builder
				hasTextContent := false
				hasReasoningContent := false
				for i := 0; i < len(partResults); i++ {
					partResult := partResults[i]
					if geminicommon.HasUnsupportedPartPayload(partResult, "text", "functionCall", "inlineData", "inline_data", "audioTranscription", "audio_transcription") {
						delete(p.LastToolCallIndex, candidateIndex)
						if p.ActiveToolCall[candidateIndex] != nil {
							p.HasIncompleteToolCall[candidateIndex] = true
							p.ActiveToolCall[candidateIndex] = nil
						}
						sawNoopFunctionCall = true
						continue
					}
					partTextResult := partResult.Get("text")
					functionCallResult := partResult.Get("functionCall")
					inlineDataResult := partResult.Get("inlineData")
					if !inlineDataResult.Exists() {
						inlineDataResult = partResult.Get("inline_data")
					}
					thoughtSignatureResult := partResult.Get("thoughtSignature")
					if !thoughtSignatureResult.Exists() {
						thoughtSignatureResult = partResult.Get("thought_signature")
					}

					// Speech-to-text models (gemini-3.5-transcribe) deliver the
					// transcript in an audioTranscription part instead of text.
					audioTranscriptionResult := partResult.Get("audioTranscription")
					if !audioTranscriptionResult.Exists() {
						audioTranscriptionResult = partResult.Get("audio_transcription")
					}
					if audioTranscriptionResult.Exists() && !partTextResult.Exists() {
						partTextResult = audioTranscriptionResult.Get("text")
					}

					hasThoughtSignature := thoughtSignatureResult.Exists() && thoughtSignatureResult.String() != ""
					hasTextPayload := partTextResult.Exists() && partTextResult.String() != ""
					hasContentPayload := hasTextPayload || functionCallResult.Exists() || inlineDataResult.Exists()

					thoughtSignature := geminiOpenAIToolThoughtSignature(thoughtSignatureResult.String())
					// A late signature is still a tool delta even without argument bytes.
					if hasThoughtSignature && !hasContentPayload {
						appendToolSignature(thoughtSignature)
						if p.ActiveToolCall[candidateIndex] != nil {
							sawNoopFunctionCall = true
						}
						continue
					}

					if partTextResult.Exists() {
						text := partTextResult.String()
						if text != "" {
							delete(p.LastToolCallIndex, candidateIndex)
						}
						if p.ActiveToolCall[candidateIndex] != nil {
							if text == "" {
								sawNoopFunctionCall = true
								continue
							}
							p.HasIncompleteToolCall[candidateIndex] = true
							p.ActiveToolCall[candidateIndex] = nil
						}
						setAssistantRole()
						// Handle text content, distinguishing between regular content and reasoning/thoughts.
						if partResult.Get("thought").Bool() {
							hasReasoningContent = true
							reasoningContent.WriteString(text)
						} else {
							hasTextContent = true
							textContent.WriteString(text)
						}
					} else if functionCallResult.Exists() {
						// Handle function call content.
						if active := p.ActiveToolCall[candidateIndex]; active != nil && active.CanContinueWith(functionCallResult) {
							p.SawToolCall[candidateIndex] = true
							delta, done := active.Assembler.PushFunctionCall(functionCallResult)
							if active.Assembler.Err() != nil {
								p.HasIncompleteToolCall[candidateIndex] = true
								p.ActiveToolCall[candidateIndex] = nil
								sawNoopFunctionCall = true
								continue
							}
							if done {
								p.ActiveToolCall[candidateIndex] = nil
							}
							if delta != "" || thoughtSignature != "" {
								ensureToolCallsArray()
								fcDoc := ojson.NewDocString(`{"index":0}`)
								_ = fcDoc.Set("index", active.Index)
								if delta != "" {
									_ = translatorcommon.SetStringWithoutHTMLEscapeDoc(fcDoc, "function.arguments", delta)
								}
								if thoughtSignature != "" {
									_ = fcDoc.Set("extra_content.google.thought_signature", thoughtSignature)
								}
								setAssistantRole()
								_ = templateDoc.SetRawBytes("choices.0.delta.tool_calls.-1", fcDoc.Bytes())
							} else {
								sawNoopFunctionCall = true
							}
						} else if translatorcommon.IsVertexStreamingFunctionCall(functionCallResult) {
							if p.ActiveToolCall[candidateIndex] != nil {
								p.HasIncompleteToolCall[candidateIndex] = true
								p.ActiveToolCall[candidateIndex] = nil
							}
							rawName := strings.Clone(strings.TrimSpace(functionCallResult.Get("name").String()))
							if rawName == "" {
								p.HasIncompleteToolCall[candidateIndex] = true
								sawNoopFunctionCall = true
								continue
							}
							fcName := strings.Clone(util.RestoreSanitizedToolName(p.SanitizedNameMap, rawName))
							upstreamID := strings.Clone(strings.TrimSpace(functionCallResult.Get("id").String()))
							fcID := upstreamID
							if fcID == "" {
								fcID = fmt.Sprintf("%s-%d-%d", fcName, time.Now().UnixNano(), atomic.AddUint64(&functionCallIDCounter, 1))
							}
							functionCallIndex := p.FunctionIndex[candidateIndex]
							active := translatorcommon.NewVertexStreamingToolCall(rawName, fcName, upstreamID, fcID, functionCallIndex)
							delta, done := active.Assembler.PushFunctionCall(functionCallResult)
							if active.Assembler.Err() != nil {
								p.HasIncompleteToolCall[candidateIndex] = true
								sawNoopFunctionCall = true
								continue
							}
							p.SawToolCall[candidateIndex] = true
							p.FunctionIndex[candidateIndex]++
							p.LastToolCallIndex[candidateIndex] = functionCallIndex
							if !done {
								p.ActiveToolCall[candidateIndex] = active
							}

							ensureToolCallsArray()

							fcDoc := ojson.NewDocString(`{"id":"","index":0,"type":"function","function":{"name":"","arguments":""}}`)
							_ = fcDoc.Set("id", fcID)
							_ = fcDoc.Set("index", functionCallIndex)
							_ = fcDoc.Set("function.name", fcName)
							_ = translatorcommon.SetStringWithoutHTMLEscapeDoc(fcDoc, "function.arguments", delta)
							if thoughtSignature != "" {
								_ = fcDoc.Set("extra_content.google.thought_signature", thoughtSignature)
							}
							setAssistantRole()
							_ = templateDoc.SetRawBytes("choices.0.delta.tool_calls.-1", fcDoc.Bytes())
						} else {
							if p.ActiveToolCall[candidateIndex] != nil {
								p.HasIncompleteToolCall[candidateIndex] = true
								p.ActiveToolCall[candidateIndex] = nil
							}
							rawName := strings.TrimSpace(functionCallResult.Get("name").String())
							if rawName == "" && !functionCallResult.Get("args").IsObject() {
								appendToolSignature(thoughtSignature)
								sawNoopFunctionCall = true
								continue
							}
							p.SawToolCall[candidateIndex] = true

							// Retrieve the function index for this specific candidate.
							functionCallIndex := p.FunctionIndex[candidateIndex]
							p.FunctionIndex[candidateIndex]++
							p.LastToolCallIndex[candidateIndex] = functionCallIndex

							ensureToolCallsArray()

							fcDoc := ojson.NewDocString(`{"id":"","index":0,"type":"function","function":{"name":"","arguments":"{}"}}`)
							fcName := util.RestoreSanitizedToolName(p.SanitizedNameMap, rawName)
							fcID := strings.TrimSpace(functionCallResult.Get("id").String())
							if fcID == "" {
								fcID = fmt.Sprintf("%s-%d-%d", fcName, time.Now().UnixNano(), atomic.AddUint64(&functionCallIDCounter, 1))
							}
							_ = fcDoc.Set("id", fcID)
							_ = fcDoc.Set("index", functionCallIndex)
							_ = fcDoc.Set("function.name", fcName)
							if fcArgsResult := functionCallResult.Get("args"); fcArgsResult.IsObject() {
								_ = fcDoc.Set("function.arguments", fcArgsResult.Raw)
							}
							if thoughtSignature != "" {
								_ = fcDoc.Set("extra_content.google.thought_signature", thoughtSignature)
							}
							setAssistantRole()
							_ = templateDoc.SetRawBytes("choices.0.delta.tool_calls.-1", fcDoc.Bytes())
						}
					} else if inlineDataResult.Exists() {
						delete(p.LastToolCallIndex, candidateIndex)
						if p.ActiveToolCall[candidateIndex] != nil {
							p.HasIncompleteToolCall[candidateIndex] = true
							p.ActiveToolCall[candidateIndex] = nil
						}
						if partResult.Get("thought").Bool() {
							sawNoopFunctionCall = true
							continue
						}
						data := inlineDataResult.Get("data").String()
						if data == "" {
							sawNoopFunctionCall = true
							continue
						}
						mimeType := inlineDataResult.Get("mimeType").String()
						if mimeType == "" {
							mimeType = inlineDataResult.Get("mime_type").String()
						}
						if mimeType == "" {
							mimeType = "image/png"
						}
						imageURL := fmt.Sprintf("data:%s;base64,%s", mimeType, data)
						if imagesCount == 0 {
							_ = templateDoc.SetRaw("choices.0.delta.images", `[]`)
						}
						imageIndex := p.ImageIndex[candidateIndex]
						p.ImageIndex[candidateIndex]++
						imagesCount++
						imageDoc := ojson.NewDocString(`{"type":"image_url","image_url":{"url":""}}`)
						_ = imageDoc.Set("index", imageIndex)
						_ = imageDoc.Set("image_url.url", imageURL)
						setAssistantRole()
						_ = templateDoc.SetRawBytes("choices.0.delta.images.-1", imageDoc.Bytes())
					}
				}
				if hasTextContent {
					_ = templateDoc.Set("choices.0.delta.content", textContent.String())
				}
				if hasReasoningContent {
					_ = templateDoc.Set("choices.0.delta.reasoning_content", reasoningContent.String())
				}
				hasNonEmptyDelta = textContent.Len() > 0 || reasoningContent.Len() > 0 || toolCallsInitialized || imagesCount > 0
			}

			upstreamFinishReason := p.UpstreamFinishReason[candidateIndex]
			sawToolCall := p.SawToolCall[candidateIndex]
			isFinalChunk := !p.SawFinishReason[candidateIndex] && upstreamFinishReason != "" && usageExists && p.ActiveToolCall[candidateIndex] == nil && !p.HasIncompleteToolCall[candidateIndex]

			if isFinalChunk {
				p.SawFinishReason[candidateIndex] = true
				finishReason, nativeFinishReason := resolveGeminiOpenAIFinishReason(upstreamFinishReason, sawToolCall)
				terminalDoc := buildGeminiOpenAITerminalChunkDoc(p, candidateIndex, finishReason, nativeFinishReason, usageResult)
				if hasNonEmptyDelta {
					// Strict Chat Completions parsers reject chunks that combine a delta payload
					// with a non-null finish_reason, so emit the payload chunk first and finish
					// the choice in a dedicated terminal chunk.
					responseStrings = append(responseStrings, templateDoc.Bytes())
				}
				responseStrings = append(responseStrings, terminalDoc.Bytes())
				return true
			}

			if p.SawFinishReason[candidateIndex] && !hasNonEmptyDelta {
				return true
			}

			if sawNoopFunctionCall && !assistantRoleSet && !usageExists {
				return true
			}

			if usageExists {
				applyGeminiOpenAIUsageMetadataDoc(templateDoc, usageResult)
			}

			responseStrings = append(responseStrings, templateDoc.Bytes())
			return true // continue loop
		})
	} else {
		// If there are no candidates (e.g., a pure usageMetadata chunk), return the usage chunk if present.
		if usageExists && len(responseStrings) == 0 {
			if upstreamFinishReason := p.UpstreamFinishReason[0]; upstreamFinishReason != "" && !p.SawFinishReason[0] && p.ActiveToolCall[0] == nil && !p.HasIncompleteToolCall[0] {
				p.SawFinishReason[0] = true
				finishReason, nativeFinishReason := resolveGeminiOpenAIFinishReason(upstreamFinishReason, p.SawToolCall[0])
				terminalDoc := buildGeminiOpenAITerminalChunkDoc(p, 0, finishReason, nativeFinishReason, usageResult)
				responseStrings = append(responseStrings, terminalDoc.Bytes())
			} else if !p.SawFinishReason[0] {
				chunkDoc := ojson.NewDoc(baseTemplate)
				applyGeminiOpenAIUsageMetadataDoc(chunkDoc, usageResult)
				responseStrings = append(responseStrings, chunkDoc.Bytes())
			}
		}
	}

	return responseStrings
}

func buildGeminiOpenAITerminalChunkDoc(p *convertGeminiResponseToOpenAIChatParams, candidateIndex int, finishReason, nativeFinishReason string, usageResult ojson.Result) *ojson.Doc {
	terminalDoc := ojson.NewDocString(`{"id":"","object":"chat.completion.chunk","created":0,"model":"model","choices":[{"index":0,"delta":{},"finish_reason":null,"native_finish_reason":null}]}`)
	_ = terminalDoc.Set("created", p.UnixTimestamp)
	if p.ModelVersion != "" {
		_ = terminalDoc.Set("model", p.ModelVersion)
	}
	if p.ResponseID != "" {
		_ = terminalDoc.Set("id", p.ResponseID)
	}
	if usageResult.Exists() {
		applyGeminiOpenAIUsageMetadataDoc(terminalDoc, usageResult)
	}
	_ = terminalDoc.Set("choices.0.index", candidateIndex)
	_ = terminalDoc.Set("choices.0.finish_reason", finishReason)
	_ = terminalDoc.Set("choices.0.native_finish_reason", nativeFinishReason)
	return terminalDoc
}

// ConvertGeminiResponseToOpenAINonStream converts a non-streaming Gemini response to a non-streaming OpenAI response.
// This function processes the complete Gemini response and transforms it into a single OpenAI-compatible
// JSON response. It handles message content, tool calls, reasoning content, and usage metadata, combining all
// the information into a single response that matches the OpenAI API format.
//
// Parameters:
//   - ctx: The context for the request, used for cancellation and timeout handling
//   - modelName: The name of the model being used for the response (unused in current implementation)
//   - rawJSON: The raw JSON response from the Gemini API
//   - param: A pointer to a parameter object for the conversion (unused in current implementation)
//
// Returns:
//   - []byte: An OpenAI-compatible JSON response containing all message content and metadata
func ConvertGeminiResponseToOpenAINonStream(_ context.Context, _ string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, _ *any) []byte {
	return ConvertGeminiResponseToOpenAINonStreamWithMediaMIMEType(originalRequestRawJSON, requestRawJSON, rawJSON, nil)
}

// ConvertGeminiResponseToOpenAINonStreamWithMediaMIMEType allows the upstream
// adapter to resolve inline media without changing other Gemini callers.
func ConvertGeminiResponseToOpenAINonStreamWithMediaMIMEType(originalRequestRawJSON, requestRawJSON, rawJSON []byte, mediaMIMEType func(ojson.Result) string) []byte {
	sanitizedNameMap := geminiOpenAISanitizedToolNameMap(originalRequestRawJSON)
	var unixTimestamp int64
	// Initialize template with an empty choices array to support multiple candidates.
	templateDoc := ojson.NewDocString(`{"id":"","object":"chat.completion","created":123456,"model":"model","choices":[]}`)

	if modelVersionResult := ojson.GetBytesNoCopy(rawJSON, "modelVersion"); modelVersionResult.Exists() {
		_ = templateDoc.Set("model", modelVersionResult.String())
	}

	if createTimeResult := ojson.GetBytesNoCopy(rawJSON, "createTime"); createTimeResult.Exists() {
		t, err := time.Parse(time.RFC3339Nano, createTimeResult.String())
		if err == nil {
			unixTimestamp = t.Unix()
		}
		_ = templateDoc.Set("created", unixTimestamp)
	} else {
		_ = templateDoc.Set("created", unixTimestamp)
	}

	if responseIDResult := ojson.GetBytesNoCopy(rawJSON, "responseId"); responseIDResult.Exists() {
		_ = templateDoc.Set("id", responseIDResult.String())
	}

	if usageResult := ojson.GetBytesNoCopy(rawJSON, "usageMetadata"); usageResult.Exists() {
		_ = templateDoc.Set("usage.completion_tokens", usageResult.Get("candidatesTokenCount").Int()+usageResult.Get("thoughtsTokenCount").Int())
		if totalTokenCountResult := usageResult.Get("totalTokenCount"); totalTokenCountResult.Exists() {
			_ = templateDoc.Set("usage.total_tokens", totalTokenCountResult.Int())
		}
		promptTokenCount := usageResult.Get("promptTokenCount").Int()
		thoughtsTokenCount := usageResult.Get("thoughtsTokenCount").Int()
		cachedTokenCount := usageResult.Get("cachedContentTokenCount").Int()
		_ = templateDoc.Set("usage.prompt_tokens", promptTokenCount)
		if thoughtsTokenCount > 0 {
			_ = templateDoc.Set("usage.completion_tokens_details.reasoning_tokens", thoughtsTokenCount)
		}
		// Include cached token count if present (indicates prompt caching is working)
		if cachedTokenCount > 0 {
			if err := templateDoc.Set("usage.prompt_tokens_details.cached_tokens", cachedTokenCount); err != nil {
				log.Warnf("gemini openai response: failed to set cached_tokens in non-streaming: %v", err)
			}
		}
	}

	// Process the main content part of the response for all candidates.
	candidates := ojson.GetBytesNoCopy(rawJSON, "candidates")
	if candidates.IsArray() {
		var choicesList [][]byte
		candidates.ForEach(func(_, candidate ojson.Result) bool {
			// Construct a single Choice object.
			choiceDoc := ojson.NewDocString(`{"index":0,"message":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":null},"finish_reason":null,"native_finish_reason":null}`)

			// Set the index for this choice.
			_ = choiceDoc.Set("index", candidate.Get("index").Int())

			// Set finish reason.
			if finishReasonResult := candidate.Get("finishReason"); finishReasonResult.Type == ojson.String {
				if rawReason := strings.TrimSpace(finishReasonResult.String()); rawReason != "" {
					finishReason := strings.ToLower(rawReason)
					if strings.EqualFold(rawReason, "MAX_TOKENS") {
						finishReason = "length"
					} else if isGeminiContentFilterFinishReason(rawReason) {
						finishReason = "content_filter"
					}
					_ = choiceDoc.Set("finish_reason", finishReason)
					_ = choiceDoc.Set("native_finish_reason", strings.ToLower(rawReason))
				}
			}

			partsResult := candidate.Get("content.parts")
			hasFunctionCall := false
			if partsResult.IsArray() {
				partsResults := partsResult.Array()
				var toolCallDocs []*ojson.Doc
				var lastToolCall *ojson.Doc
				var images [][]byte
				var textContent strings.Builder
				var reasoningContent strings.Builder
				hasTextContent := false
				hasReasoningContent := false

				for i := 0; i < len(partsResults); i++ {
					partResult := partsResults[i]
					if geminicommon.HasUnsupportedPartPayload(partResult, "text", "functionCall", "inlineData", "inline_data", "audioTranscription", "audio_transcription") {
						lastToolCall = nil
						continue
					}
					partTextResult := partResult.Get("text")
					functionCallResult := partResult.Get("functionCall")
					inlineDataResult := partResult.Get("inlineData")
					if !inlineDataResult.Exists() {
						inlineDataResult = partResult.Get("inline_data")
					}
					thoughtSignatureResult := partResult.Get("thoughtSignature")
					if !thoughtSignatureResult.Exists() {
						thoughtSignatureResult = partResult.Get("thought_signature")
					}

					// Speech-to-text models (gemini-3.5-transcribe) deliver the
					// transcript in an audioTranscription part instead of text.
					audioTranscriptionResult := partResult.Get("audioTranscription")
					if !audioTranscriptionResult.Exists() {
						audioTranscriptionResult = partResult.Get("audio_transcription")
					}
					if audioTranscriptionResult.Exists() && !partTextResult.Exists() {
						partTextResult = audioTranscriptionResult.Get("text")
					}

					hasThoughtSignature := thoughtSignatureResult.Exists() && thoughtSignatureResult.String() != ""
					hasTextPayload := partTextResult.Exists() && partTextResult.String() != ""
					hasContentPayload := hasTextPayload || functionCallResult.Exists() || inlineDataResult.Exists()

					// Keep a detached signature on its preceding tool, not across text or images.
					if hasThoughtSignature && !hasContentPayload {
						if signature := geminiOpenAIToolThoughtSignature(thoughtSignatureResult.String()); signature != "" && lastToolCall != nil {
							_ = lastToolCall.Set("extra_content.google.thought_signature", signature)
						}
						continue
					}

					if partTextResult.Exists() {
						if partTextResult.String() != "" {
							lastToolCall = nil
						}
						// Append text content, distinguishing between regular content and reasoning.
						if partResult.Get("thought").Bool() {
							hasReasoningContent = true
							reasoningContent.WriteString(partTextResult.String())
						} else {
							hasTextContent = true
							textContent.WriteString(partTextResult.String())
						}
					} else if functionCallResult.Exists() {
						// Append function call content to the tool_calls array.
						hasFunctionCall = true
						fcItemDoc := ojson.NewDocString(`{"id":"","type":"function","function":{"name":"","arguments":"{}"}}`)
						fcName := util.RestoreSanitizedToolName(sanitizedNameMap, functionCallResult.Get("name").String())
						fcID := strings.TrimSpace(functionCallResult.Get("id").String())
						if fcID == "" {
							fcID = fmt.Sprintf("%s-%d-%d", fcName, time.Now().UnixNano(), atomic.AddUint64(&functionCallIDCounter, 1))
						}
						_ = fcItemDoc.Set("id", fcID)
						_ = fcItemDoc.Set("function.name", fcName)
						if fcArgsResult := functionCallResult.Get("args"); fcArgsResult.IsObject() {
							_ = fcItemDoc.Set("function.arguments", fcArgsResult.Raw)
						}
						if signature := geminiOpenAIToolThoughtSignature(thoughtSignatureResult.String()); signature != "" {
							_ = fcItemDoc.Set("extra_content.google.thought_signature", signature)
						}
						toolCallDocs = append(toolCallDocs, fcItemDoc)
						lastToolCall = fcItemDoc
					} else if inlineDataResult.Exists() {
						lastToolCall = nil
						if partResult.Get("thought").Bool() {
							continue
						}
						data := inlineDataResult.Get("data").String()
						var mimeType string
						if mediaMIMEType != nil {
							data = inlineDataResult.Get("data").Str
							mimeType = mediaMIMEType(inlineDataResult)
							if data == "" || mimeType == "" {
								translatorcommon.SetInlineMediaWarning(templateDoc)
								continue
							}
						}
						if data != "" {
							if mediaMIMEType == nil {
								mimeType = inlineDataResult.Get("mimeType").String()
								if mimeType == "" {
									mimeType = inlineDataResult.Get("mime_type").String()
								}
								if mimeType == "" {
									mimeType = "image/png"
								}
							}
							imageURL := fmt.Sprintf("data:%s;base64,%s", mimeType, data)
							imageDoc := ojson.NewDocString(`{"type":"image_url","image_url":{"url":""}}`)
							_ = imageDoc.Set("index", len(images))
							_ = imageDoc.Set("image_url.url", imageURL)
							images = append(images, imageDoc.Bytes())
						}
					}
				}

				if hasTextContent {
					_ = choiceDoc.Set("message.content", textContent.String())
				}
				if hasReasoningContent {
					_ = choiceDoc.Set("message.reasoning_content", reasoningContent.String())
				}
				if len(toolCallDocs) > 0 {
					toolCalls := make([][]byte, len(toolCallDocs))
					for i, toolCallDoc := range toolCallDocs {
						toolCalls[i] = toolCallDoc.Bytes()
					}
					_ = choiceDoc.SetRawBytes("message.tool_calls", translatorcommon.JoinRawArray(toolCalls))
				}
				if len(images) > 0 {
					_ = choiceDoc.SetRawBytes("message.images", translatorcommon.JoinRawArray(images))
				}
			}

			if hasFunctionCall {
				_ = choiceDoc.Set("finish_reason", "tool_calls")
				_ = choiceDoc.Set("native_finish_reason", "tool_calls")
			}

			// Append the constructed choice to the main choices array.
			choicesList = append(choicesList, choiceDoc.Bytes())
			return true
		})
		if len(choicesList) > 0 {
			translatorcommon.SetRawArrayItemsDoc(templateDoc, "choices", choicesList)
		}
	}

	return templateDoc.Bytes()
}

func resolveGeminiOpenAIFinishReason(upstreamFinishReason string, sawToolCall bool) (finishReason, nativeFinishReason string) {
	switch {
	case sawToolCall:
		finishReason = "tool_calls"
	case upstreamFinishReason == "MAX_TOKENS":
		finishReason = "length"
	case isGeminiContentFilterFinishReason(upstreamFinishReason):
		finishReason = "content_filter"
	default:
		finishReason = "stop"
	}
	nativeFinishReason = "stop"
	if upstreamFinishReason != "" {
		nativeFinishReason = strings.ToLower(upstreamFinishReason)
	}
	return finishReason, nativeFinishReason
}

func applyGeminiOpenAIUsageMetadataDoc(templateDoc *ojson.Doc, usageResult ojson.Result) {
	cachedTokenCount := usageResult.Get("cachedContentTokenCount").Int()
	_ = templateDoc.Set("usage.completion_tokens", usageResult.Get("candidatesTokenCount").Int()+usageResult.Get("thoughtsTokenCount").Int())
	if totalTokenCountResult := usageResult.Get("totalTokenCount"); totalTokenCountResult.Exists() {
		_ = templateDoc.Set("usage.total_tokens", totalTokenCountResult.Int())
	}
	promptTokenCount := usageResult.Get("promptTokenCount").Int()
	thoughtsTokenCount := usageResult.Get("thoughtsTokenCount").Int()
	_ = templateDoc.Set("usage.prompt_tokens", promptTokenCount)
	if thoughtsTokenCount > 0 {
		_ = templateDoc.Set("usage.completion_tokens_details.reasoning_tokens", thoughtsTokenCount)
	}
	if cachedTokenCount > 0 {
		if err := templateDoc.Set("usage.prompt_tokens_details.cached_tokens", cachedTokenCount); err != nil {
			log.Warnf("gemini openai response: failed to set cached_tokens in streaming: %v", err)
		}
	}
}

func isGeminiContentFilterFinishReason(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY", "MALFORMED_RESPONSE", "MALFORMED_FUNCTION_CALL":
		return true
	default:
		return false
	}
}

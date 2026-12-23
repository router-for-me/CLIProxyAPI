package responses

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/gemini/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

const geminiResponsesThoughtSignature = "skip_thought_signature_validator"

func ConvertOpenAIResponsesRequestToGemini(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	return convertOpenAIResponsesRequestToGemini(modelName, inputRawJSON, stream)
}

func convertOpenAIResponsesRequestToGemini(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	rawJSON := inputRawJSON
	var drops translatorcommon.UserTurnDrops

	// Note: stream parameter is part of the fixed method signature
	targetProvider := sigcompat.SignatureProviderFromModelName(modelName)
	isClaudeTarget := targetProvider == sigcompat.SignatureProviderClaude
	useGeminiNativeReasoningLayout := targetProvider == sigcompat.SignatureProviderGemini
	_ = stream // Unused but required by interface

	// Base Gemini API template (do not include thinkingConfig by default)
	outDoc := ojson.NewDocString(`{"contents":[]}`)

	root := util.ParseGJSONBytesNoCopy(rawJSON)

	// Extract tools and forward map early so request contents and toolDeclarations use the exact same forward map
	functionDeclarations, forwardMap, reverseMap := util.BuildGeminiFunctionDeclarations(root)
	var toolBlocks [][]byte
	hasGoogleSearch := false
	if HasResponsesWebSearchTool(root) && ModelSupportsWebSearch(modelName) && AllowsResponsesWebSearchToolChoice(root) {
		googleSearchBlock := []byte(`{"googleSearch":{}}`)
		if allowedDomains := ExtractResponsesWebSearchAllowedDomains(root); len(allowedDomains) > 0 {
			if domainsJSON, errMarshal := json.Marshal(allowedDomains); errMarshal == nil {
				googleSearchBlock, _ = ojson.SetRawBytes(googleSearchBlock, "googleSearch.includedDomains", domainsJSON)
			}
		}
		toolBlocks = append(toolBlocks, googleSearchBlock)
		hasGoogleSearch = true
	}

	// Extract Responses image_generation tool config only when the target model
	// supports Gemini image output and tool_choice permits image_generation.
	var imageGenTool ojson.Result
	var imageGenMaskPart []byte
	if modelSupportsImageGenerationForRequest(modelName, strings.TrimSpace(root.Get("model").String())) && AllowsResponsesImageGenerationToolChoice(root) {
		if toolsArr := root.Get("tools"); toolsArr.Exists() && toolsArr.IsArray() {
			toolsArr.ForEach(func(_, tool ojson.Result) bool {
				if strings.EqualFold(strings.TrimSpace(tool.Get("type").String()), "image_generation") {
					imageGenTool = tool
					return false
				}
				return true
			})
		}
		if imageGenTool.Exists() {
			var errMask error
			imageGenMaskPart, errMask = openAIResponsesImageMaskPart(imageGenTool)
			if errMask != nil {
				return nil, errMask
			}
		}
	}

	toolChoice := root.Get("tool_choice")
	var allowedToolsConfig []byte
	handledAllowedTools := false
	if len(functionDeclarations) > 0 && toolChoice.Exists() {
		functionDeclarations, allowedToolsConfig, handledAllowedTools = util.FilterGeminiFunctionDeclarationsByResponsesToolChoice(
			toolChoice,
			functionDeclarations,
			forwardMap,
			reverseMap,
		)
	}

	if len(functionDeclarations) > 0 {
		fnBlock := []byte(`{"functionDeclarations":[]}`)
		fnBlock, _ = ojson.SetRawBytes(fnBlock, "functionDeclarations", translatorcommon.JoinRawArray(functionDeclarations))
		toolBlocks = append(toolBlocks, fnBlock)
	}
	if len(toolBlocks) > 0 {
		_ = outDoc.SetRawBytes("tools", translatorcommon.JoinRawArray(toolBlocks))
	}

	// Handle tool_choice if present (only configure function calling when function declarations exist,
	// or when allowed_tools filtered out all functions without leaving a built-in search tool).
	if handledAllowedTools {
		if len(functionDeclarations) > 0 || !hasGoogleSearch {
			_ = outDoc.SetRawBytes("toolConfig.functionCallingConfig", allowedToolsConfig)
		}
	} else if len(functionDeclarations) > 0 && toolChoice.Exists() {
		if toolConfig, ok := util.ConvertResponsesToolChoiceToGemini(toolChoice, forwardMap); ok {
			_ = outDoc.SetRawBytes("toolConfig.functionCallingConfig", toolConfig)
		}
	}
	// Gemini rejects built-in googleSearch combined with functionDeclarations
	// unless server-side tool invocations are declared.
	if hasGoogleSearch && len(functionDeclarations) > 0 {
		_ = outDoc.Set("toolConfig.includeServerSideToolInvocations", true)
	}

	// Extract system instruction from OpenAI "instructions" field.
	systemParts := make([][]byte, 0, 2)
	if instructions := root.Get("instructions"); instructions.Exists() && instructions.Type == ojson.String && instructions.String() != "" {
		part := []byte(`{"text":""}`)
		part, _ = ojson.SetBytes(part, "text", instructions.String())
		systemParts = append(systemParts, part)
	}

	// Convert input messages to Gemini contents format
	if input := root.Get("input"); input.Exists() && input.IsArray() {
		inputItems, hasGeminiCarrier := normalizeGeminiResponsesCarriers(restoreGeminiResponsesTextSignatures(modelName, normalizeOpenAIResponsesToolSearchItems(input.Array(), forwardMap)))
		if hasGeminiCarrier && !isClaudeTarget {
			useGeminiNativeReasoningLayout = true
		}
		inputItems = translatorcommon.NormalizeResponsesToolCallOutputs(inputItems)
		items := pairOpenAIResponsesReasoningWithFunctionCalls(inputItems)
		contentItems := make([][]byte, 0, len(items))
		functionNamesByCallID := make(map[string]string)
		pendingFunctionCallIDs := make([]string, 0)
		for _, item := range items {
			itemType := item.Get("type").String()
			if itemType == "function_call" || itemType == "custom_tool_call" {
				callID := extractOpenAIResponsesCallID(item)
				if _, exists := functionNamesByCallID[callID]; !exists {
					name := item.Get("name").String()
					if ns := item.Get("namespace").String(); ns != "" {
						name = util.QualifyResponsesNamespaceToolName(ns, name)
					}
					functionNamesByCallID[callID] = util.MapResponsesToolName(forwardMap, name)
				}
			}
		}

		normalized := items
		if useGeminiNativeReasoningLayout {
			normalized = reorderOpenAIResponsesDetachedReasoning(normalized)
		}
		consumedFunctionOutputIndexes := make(map[int]bool)
		hasEncounteredConversation := false
		var pendingDeveloperParts [][]byte
		for i := 0; i < len(normalized); i++ {
			if consumedFunctionOutputIndexes[i] {
				continue
			}
			item := normalized[i]
			itemType := item.Get("type").String()
			itemRole := item.Get("role").String()
			if itemType == "" && itemRole != "" {
				itemType = "message"
			} else if isResponsesContentPartType(itemType) && itemRole == "" {
				itemType = "message"
				itemRole = "user"
			}

			switch itemType {
			case "message":
				if strings.EqualFold(itemRole, "system") || strings.EqualFold(itemRole, "developer") {
					if !hasEncounteredConversation {
						pendingFunctionCallIDs = nil
						if contentArray := item.Get("content"); contentArray.Exists() {
							if contentArray.IsArray() {
								contentArray.ForEach(func(_, contentItem ojson.Result) bool {
									part := []byte(`{"text":""}`)
									part, _ = ojson.SetBytes(part, "text", contentItem.Get("text").String())
									systemParts = append(systemParts, part)
									return true
								})
							} else if contentArray.Type == ojson.String {
								part := []byte(`{"text":""}`)
								part, _ = ojson.SetBytes(part, "text", contentArray.String())
								systemParts = append(systemParts, part)
							}
						}
						continue
					}

					var devParts [][]byte
					if contentArray := item.Get("content"); contentArray.Exists() {
						if contentArray.IsArray() {
							var texts []string
							contentArray.ForEach(func(_, contentItem ojson.Result) bool {
								text := contentItem.Get("text").String()
								if text == "" && contentItem.Type == ojson.String {
									text = contentItem.String()
								}
								if text != "" {
									texts = append(texts, text)
								}
								return true
							})
							if len(texts) > 0 {
								joined := strings.Join(texts, "\n")
								if strings.TrimSpace(joined) != "" {
									part := []byte(`{"text":""}`)
									part, _ = ojson.SetBytes(part, "text", translatorcommon.SystemReminderText(joined))
									devParts = append(devParts, part)
								}
							}
						} else if contentArray.Type == ojson.String && contentArray.String() != "" {
							text := contentArray.String()
							if strings.TrimSpace(text) != "" {
								part := []byte(`{"text":""}`)
								part, _ = ojson.SetBytes(part, "text", translatorcommon.SystemReminderText(text))
								devParts = append(devParts, part)
							}
						}
					}
					if len(devParts) > 0 {
						if len(pendingFunctionCallIDs) > 0 {
							pendingDeveloperParts = append(pendingDeveloperParts, devParts...)
						} else {
							contentItems = append(contentItems, geminiContent("user", devParts))
						}
					}
					continue
				}

				hasEncounteredConversation = true
				if _, isAssistantOutput := openAIResponsesAssistantVisibleText(item); !isAssistantOutput {
					if len(pendingFunctionCallIDs) > 0 {
						anyHasFutureOutput := false
						for _, callID := range pendingFunctionCallIDs {
							if responsesHasMatchingOutput(normalized[i:], callID) {
								anyHasFutureOutput = true
								break
							}
						}
						if !anyHasFutureOutput {
							var synthesizedParts [][]byte
							for _, callID := range pendingFunctionCallIDs {
								synthesizedParts = append(synthesizedParts, buildOpenAIResponsesSynthesizedFunctionResponsePart(callID, functionNamesByCallID))
							}
							if len(synthesizedParts) > 0 {
								contentItems = append(contentItems, geminiContent("user", synthesizedParts))
							}
							pendingFunctionCallIDs = nil
						}
					}
					if len(pendingDeveloperParts) > 0 {
						contentItems = append(contentItems, geminiContent("user", pendingDeveloperParts))
						pendingDeveloperParts = nil
					}
				}

				// Handle regular messages
				// Note: In Responses format, model outputs may appear as content items with type "output_text"
				// even when the message.role is "user". We split such items into distinct Gemini messages
				// with roles derived from the content type to match docs/convert-2.md.
				contentArray := item.Get("content")
				var partsToProcess []ojson.Result
				if contentArray.Exists() && contentArray.IsArray() {
					partsToProcess = contentArray.Array()
				} else if isResponsesContentPartType(item.Get("type").String()) {
					partsToProcess = append(partsToProcess, item)
					for i+1 < len(normalized) {
						nextItem := normalized[i+1]
						nextType := nextItem.Get("type").String()
						nextRole := nextItem.Get("role").String()
						if nextRole == "" && isResponsesContentPartType(nextType) {
							partsToProcess = append(partsToProcess, nextItem)
							i++
						} else {
							break
						}
					}
				}

				if len(partsToProcess) > 0 {
					currentRole := ""
					currentParts := make([][]byte, 0)
					// Counts the user parts this item really sends; an empty text part does not.
					userSendable := 0

					flush := func() {
						if currentRole == "" || len(currentParts) == 0 {
							currentParts = currentParts[:0]
							return
						}
						contentItems = append(contentItems, geminiContent(currentRole, currentParts))
						currentParts = currentParts[:0]
					}

					for _, contentItem := range partsToProcess {
						contentType := contentItem.Get("type").String()
						if contentType == "" {
							contentType = "input_text"
						}

						effRole := "user"
						if itemRole != "" {
							switch strings.ToLower(itemRole) {
							case "assistant", "model":
								effRole = "model"
							default:
								effRole = strings.ToLower(itemRole)
							}
						}
						if contentType == "output_text" {
							effRole = "model"
						}
						if effRole == "assistant" {
							effRole = "model"
						}

						if currentRole != "" && effRole != currentRole {
							flush()
							currentRole = ""
						}
						if currentRole == "" {
							currentRole = effRole
						}

						var partJSON []byte
						sendsContent := false
						switch contentType {
						case "input_text", "output_text", "text":
							if text := contentItem.Get("text"); text.Exists() {
								partJSON = []byte(`{"text":""}`)
								partJSON, _ = ojson.SetBytes(partJSON, "text", text.String())
								sendsContent = text.String() != ""
							}
						default:
							if part, ok := openAIResponsesPartFromBlock(contentItem); ok {
								partJSON = part
								sendsContent = true
							} else if effRole == "user" && isResponsesAttachmentPartType(contentType) {
								// Gemini has no field for a bare file id and no way to fetch
								// the bytes, so the attachment cannot be sent.
								drops.Drop(contentType)
							}
						}

						if len(partJSON) > 0 {
							currentParts = append(currentParts, partJSON)
						}
						if sendsContent && effRole == "user" {
							userSendable++
						}
					}

					flush()
					drops.EndTurn(userSendable)
				} else if contentArray.Type == ojson.String {
					effRole := "user"
					if itemRole != "" {
						switch strings.ToLower(itemRole) {
						case "assistant", "model":
							effRole = "model"
						default:
							effRole = strings.ToLower(itemRole)
						}
					}

					part := []byte(`{"text":""}`)
					part, _ = ojson.SetBytes(part, "text", contentArray.String())
					contentItems = append(contentItems, geminiContent(effRole, [][]byte{part}))
				}

			case "function_call", "custom_tool_call":
				hasEncounteredConversation = true
				rawSignature := strings.TrimSpace(item.Get("_cpa_reasoning_signature").String())
				signature := geminiResponsesThoughtSignature
				if rawSignature != "" {
					signature = sigcompat.GeminiReplaySignatureOrBypass(rawSignature, sigcompat.SignatureBlockKindGeminiFunctionCall)
				}
				thoughtSignature := ""
				if isClaudeTarget {
					thoughtSignature = rawSignature
				}
				if thoughtText := item.Get("_cpa_reasoning_summary").String(); thoughtText != "" {
					contentItems = append(contentItems, buildOpenAIResponsesReasoningFunctionCallModelContent(thoughtText, item, signature, thoughtSignature, forwardMap))
				} else if !useGeminiNativeReasoningLayout && rawSignature != "" {
					emptyThoughtSignature := signature
					if isClaudeTarget {
						emptyThoughtSignature = rawSignature
					}
					contentItems = append(contentItems, buildOpenAIResponsesEmptyReasoningFunctionCallModelContent(item, signature, emptyThoughtSignature, forwardMap))
				} else {
					contentItems = append(contentItems, buildOpenAIResponsesFunctionCallModelContent(item, signature, forwardMap))
				}
				if callID := extractOpenAIResponsesCallID(item); callID != "" {
					pendingFunctionCallIDs = append(pendingFunctionCallIDs, callID)
				}

			case "function_call_output", "custom_tool_call_output":
				hasEncounteredConversation = true
				orderedOutputs, consumedIndexes, _ := collectOpenAIResponsesFunctionCallOutputs(normalized, i, pendingFunctionCallIDs)
				end := i + 1
				for consumedIndex := range consumedIndexes {
					consumedFunctionOutputIndexes[consumedIndex] = true
					if consumedIndex >= end {
						end = consumedIndex + 1
					}
				}
				hasSubsequent := responsesHasSubsequentTurn(normalized[end:])

				outputByCallID := make(map[string]ojson.Result)
				var extraOutputs []ojson.Result
				anyMatched := false
				for _, out := range orderedOutputs {
					id := extractOpenAIResponsesCallID(out)
					if id != "" {
						outputByCallID[id] = out
					} else {
						extraOutputs = append(extraOutputs, out)
					}
				}
				for _, pendingID := range pendingFunctionCallIDs {
					if _, ok := outputByCallID[pendingID]; ok {
						anyMatched = true
						break
					}
				}

				responseParts := make([][]byte, 0, len(pendingFunctionCallIDs)+len(extraOutputs))
				stillPending := make([]string, 0, len(pendingFunctionCallIDs))

				for _, pendingID := range pendingFunctionCallIDs {
					if out, ok := outputByCallID[pendingID]; ok {
						responseParts = append(responseParts, buildOpenAIResponsesFunctionResponseParts(out, functionNamesByCallID)...)
						delete(outputByCallID, pendingID)
					} else if (hasSubsequent || anyMatched) && !responsesHasMatchingOutput(normalized[end:], pendingID) {
						responseParts = append(responseParts, buildOpenAIResponsesSynthesizedFunctionResponsePart(pendingID, functionNamesByCallID))
					} else {
						stillPending = append(stillPending, pendingID)
					}
				}

				var standaloneOutputContents [][]byte
				appendStandaloneOutput := func(out ojson.Result) {
					// Orphan outputs (no matching function_call, e.g. Codex
					// send_message_to_thread cards) must not become unpaired
					// functionResponse parts. Surface them as user text instead.
					if parts := buildOpenAIResponsesStandaloneToolOutputTextParts(out); len(parts) > 0 {
						standaloneOutputContents = append(standaloneOutputContents, geminiContent("user", parts))
					}
				}
				for _, out := range orderedOutputs {
					id := extractOpenAIResponsesCallID(out)
					if _, remaining := outputByCallID[id]; remaining {
						appendStandaloneOutput(out)
						delete(outputByCallID, id)
					}
				}
				for _, out := range extraOutputs {
					appendStandaloneOutput(out)
				}

				pendingFunctionCallIDs = stillPending
				if len(responseParts) > 0 {
					contentItems = append(contentItems, geminiContent("user", responseParts))
				}
				contentItems = append(contentItems, standaloneOutputContents...)
				if len(pendingFunctionCallIDs) == 0 && len(pendingDeveloperParts) > 0 {
					contentItems = append(contentItems, geminiContent("user", pendingDeveloperParts))
					pendingDeveloperParts = nil
				}

			case "reasoning":
				hasEncounteredConversation = true
				thoughtText := item.Get("summary.0.text").String()
				rawSignature := item.Get("encrypted_content").String()
				carrierDirection := geminiResponsesCarrierDirection(item)
				carrierTarget := geminiResponsesCarrierTarget(item)
				if strings.TrimSpace(rawSignature) == "" && i+1 < len(normalized) {
					nextReasoning := normalized[i+1]
					if nextReasoning.Get("type").String() == "reasoning" && openAIResponsesDetachedAfterOriginMatches(item.Get("id").String(), nextReasoning.Get("id").String()) && strings.TrimSpace(nextReasoning.Get("summary.0.text").String()) == "" && strings.TrimSpace(nextReasoning.Get("encrypted_content").String()) != "" {
						rawSignature = nextReasoning.Get("encrypted_content").String()
						i++
					}
				}
				signature := ""
				if trimmedRawSignature := strings.TrimSpace(rawSignature); trimmedRawSignature != "" {
					if isClaudeTarget {
						signature = trimmedRawSignature
					} else {
						signature = openAIResponsesGeminiThoughtSignature(trimmedRawSignature)
					}
				}

				visibleText := ""
				if useGeminiNativeReasoningLayout && i+1 < len(normalized) {
					next := normalized[i+1]
					canBindText := (carrierDirection == "" || carrierDirection == geminiResponsesCarrierNext) && (carrierTarget == "" || carrierTarget == geminiResponsesCarrierText || carrierTarget == geminiResponsesCarrierAny)
					canBindFunction := (carrierDirection == "" || carrierDirection == geminiResponsesCarrierNext) && (carrierTarget == "" || carrierTarget == geminiResponsesCarrierFunction || carrierTarget == geminiResponsesCarrierAny)
					if visible, ok := openAIResponsesAssistantVisibleText(next); ok && canBindText {
						visibleText = visible
						i++
					} else if (next.Get("type").String() == "function_call" || next.Get("type").String() == "custom_tool_call") && canBindFunction && strings.TrimSpace(next.Get("_cpa_reasoning_signature").String()) == "" {
						funcSig := signature
						if funcSig == "" {
							funcSig = geminiResponsesThoughtSignature
						}
						contentItems = append(contentItems, buildOpenAIResponsesReasoningFunctionCallModelContent(thoughtText, next, funcSig, "", forwardMap))
						if callID := extractOpenAIResponsesCallID(next); callID != "" {
							pendingFunctionCallIDs = append(pendingFunctionCallIDs, callID)
						}
						i++
						continue
					}
				}

				if modelContent := buildOpenAIResponsesReasoningModelContent(thoughtText, visibleText, signature, useGeminiNativeReasoningLayout); len(modelContent) > 0 {
					contentItems = append(contentItems, modelContent)
				}
			}
		}
		if len(pendingDeveloperParts) > 0 {
			contentItems = append(contentItems, geminiContent("user", pendingDeveloperParts))
			pendingDeveloperParts = nil
		}
		contentItems = coalesceAdjacentOpenAIResponsesModelContents(contentItems)
		contentItems = translatorcommon.MergeAdjacentGeminiUserContents(contentItems)
		maskBound := false
		if len(imageGenMaskPart) > 0 {
			contentItems, maskBound = appendMaskPartToGeminiUserContents(contentItems, imageGenMaskPart)
			if !maskBound {
				return nil, &translatorcommon.UnsupportedPartError{Type: "input_image_mask"}
			}
		}
		translatorcommon.SetRawArrayItemsDoc(outDoc, "contents", contentItems)
	} else if input.Exists() && input.Type == ojson.String {
		if len(imageGenMaskPart) > 0 {
			return nil, &translatorcommon.UnsupportedPartError{Type: "input_image_mask"}
		}
		partDoc := ojson.NewDocString(`{"text":""}`)
		_ = partDoc.Set("text", input.String())
		translatorcommon.SetRawArrayItemsDoc(outDoc, "contents", [][]byte{geminiContent("user", [][]byte{partDoc.Bytes()})})
	} else if len(imageGenMaskPart) > 0 {
		return nil, &translatorcommon.UnsupportedPartError{Type: "input_image_mask"}
	}
	if len(systemParts) > 0 {
		_ = outDoc.SetRawBytes("systemInstruction", geminiSystemInstruction(systemParts))
	}

	// Handle generation config from OpenAI format
	if maxOutputTokens := root.Get("max_output_tokens"); maxOutputTokens.Exists() && maxOutputTokens.Type == ojson.Number && maxOutputTokens.Int() > 0 {
		_ = outDoc.Set("generationConfig.maxOutputTokens", maxOutputTokens.Int())
	}

	// Handle temperature if present
	if temperature := root.Get("temperature"); temperature.Exists() && temperature.Type == ojson.Number {
		_ = outDoc.Set("generationConfig.temperature", temperature.Float())
	}

	// Handle top_p if present
	if topP := root.Get("top_p"); topP.Exists() && topP.Type == ojson.Number {
		_ = outDoc.Set("generationConfig.topP", topP.Float())
	}

	// Handle stop sequences
	if stopSequences := root.Get("stop_sequences"); stopSequences.Exists() && stopSequences.IsArray() {
		var sequences []string
		stopSequences.ForEach(func(_, seq ojson.Result) bool {
			if seq.Type == ojson.String && seq.String() != "" {
				sequences = append(sequences, seq.String())
			}
			return true
		})
		if len(sequences) > 0 {
			_ = outDoc.Set("generationConfig.stopSequences", sequences)
		}
	}

	applyOpenAIResponsesTextFormatToGeminiDoc(outDoc, root)

	// Map OpenAI modalities and image generation configuration onto Gemini generationConfig.
	common.ApplyOpenAIModalitiesToGeminiDoc(outDoc, "generationConfig.responseModalities", root.Get("modalities"))
	if imageGenTool.Exists() {
		common.ApplyOpenAIImageGenerationToolToGeminiDoc(outDoc, "generationConfig.imageConfig", imageGenTool, modelName)
		if n := imageGenTool.Get("n"); n.Exists() && n.Type == ojson.Number && n.Int() > 1 {
			_ = outDoc.Set("generationConfig.candidateCount", n.Int())
		}
		if !outDoc.Get("generationConfig.responseModalities").Exists() {
			if strings.EqualFold(strings.TrimSpace(toolChoice.Get("type").String()), "image_generation") {
				_ = outDoc.Set("generationConfig.responseModalities", []string{"IMAGE"})
			} else {
				_ = outDoc.Set("generationConfig.responseModalities", []string{"TEXT", "IMAGE"})
			}
		}
	}
	if imgCfg := root.Get("image_config"); imgCfg.Exists() && imgCfg.IsObject() {
		common.ApplyOpenAIImageConfigToGeminiDoc(outDoc, "generationConfig.imageConfig", imgCfg, modelName)
	} else if imgCfgCamel := root.Get("imageConfig"); imgCfgCamel.Exists() && imgCfgCamel.IsObject() {
		common.ApplyOpenAIImageConfigToGeminiDoc(outDoc, "generationConfig.imageConfig", imgCfgCamel, modelName)
	}

	// Apply thinking configuration: convert OpenAI Responses API reasoning.effort to Gemini thinkingConfig.
	// Inline translation-only mapping; capability checks happen later in ApplyThinking.
	re := root.Get("reasoning.effort")
	if re.Exists() {
		effort := strings.ToLower(strings.TrimSpace(re.String()))
		if effort != "" {
			thinkingPath := "generationConfig.thinkingConfig"
			if effort == "auto" {
				_ = outDoc.Set(thinkingPath+".thinkingBudget", -1)
			} else {
				_ = outDoc.Set(thinkingPath+".thinkingLevel", effort)
			}
		}
	}

	common.AttachDefaultSafetySettingsDoc(outDoc, "safetySettings")
	result := outDoc.Bytes()
	if useGeminiNativeReasoningLayout {
		result = sigcompat.SanitizeGeminiRequestThoughtSignatures(result, "contents")
	}
	return stripTrailingOpenAIResponsesModelPrefill(result), drops.Err()
}

var geminiImageStaticChannels = []string{
	"gemini",
	"vertex",
	"aistudio",
	"antigravity",
	"gemini-cli",
}

func isGeminiImageCapableModelInfo(info *registry.ModelInfo) bool {
	if info == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(info.Type)) {
	case "gemini", "vertex", "aistudio", "antigravity", "gemini-cli":
	default:
		return false
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(info.ID)), "imagen-") {
		return false
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(info.MetadataModelID)), "imagen-") {
		return false
	}
	hasImageOut := false
	for _, mod := range info.SupportedOutputModalities {
		if strings.EqualFold(strings.TrimSpace(mod), "image") {
			hasImageOut = true
			break
		}
	}
	if !hasImageOut {
		return false
	}
	if len(info.SupportedGenerationMethods) > 0 {
		supportsGC := false
		for _, m := range info.SupportedGenerationMethods {
			if strings.EqualFold(strings.TrimSpace(m), "generateContent") {
				supportsGC = true
				break
			}
		}
		if !supportsGC {
			return false
		}
	}
	return true
}

func lookupGeminiImageStaticModel(modelID string) bool {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return false
	}
	parsed := strings.TrimSpace(thinking.ParseSuffix(modelID).ModelName)
	if parsed == "" {
		parsed = modelID
	}
	lower := strings.ToLower(parsed)
	for _, channel := range geminiImageStaticChannels {
		if isGeminiImageCapableModelInfo(registry.LookupStaticModelInfoByChannel(parsed, channel)) {
			return true
		}
		if lower != parsed && isGeminiImageCapableModelInfo(registry.LookupStaticModelInfoByChannel(lower, channel)) {
			return true
		}
		if channel == "antigravity" {
			if family, _, ok := antigravitycatalog.BareGeminiFamilyID(parsed); ok && family != "" {
				if isGeminiImageCapableModelInfo(registry.LookupStaticModelInfoByChannel(family, channel)) {
					return true
				}
			}
		}
	}
	return false
}

func stripGeminiResponsesModelsPrefixFold(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= len("models/") && strings.EqualFold(trimmed[:len("models/")], "models/") {
		return strings.TrimSpace(trimmed[len("models/"):])
	}
	return trimmed
}

func geminiResponsesImageModelLookupCandidates(models ...string) []string {
	candidates := make([]string, 0, len(models)*8)
	appendUnique := func(cand string) {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			return
		}
		for _, existing := range candidates {
			if existing == cand {
				return
			}
		}
		candidates = append(candidates, cand)
	}
	appendWithLower := func(cand string) {
		appendUnique(cand)
		if lower := strings.ToLower(strings.TrimSpace(cand)); lower != "" {
			appendUnique(lower)
		}
	}
	for _, raw := range models {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		base := strings.TrimSpace(thinking.ParseSuffix(trimmed).ModelName)
		plain := base
		if idx := strings.LastIndex(plain, "/"); idx >= 0 {
			plain = plain[idx+1:]
		}
		plain = stripGeminiResponsesModelsPrefixFold(plain)
		plainBase := strings.TrimSpace(thinking.ParseSuffix(plain).ModelName)
		appendWithLower(trimmed)
		appendWithLower(base)
		appendWithLower(plain)
		appendWithLower(plainBase)
	}
	return candidates
}

// ModelSupportsImageGeneration reports whether modelID supports native Gemini
// generateContent image output according to Gemini-scoped registry entries or static catalog.
func ModelSupportsImageGeneration(modelID string) bool {
	return modelSupportsImageGenerationForRequest(modelID, "")
}

func modelSupportsImageGenerationForRequest(modelID, payloadModel string) bool {
	candidates := geminiResponsesImageModelLookupCandidates(modelID, payloadModel)
	if len(candidates) == 0 {
		return false
	}

	modelRegistry := registry.GetGlobalRegistry()
	vetoedExactPrefixed := false
	for _, cand := range candidates {
		providers := modelRegistry.GetModelProviders(cand)
		if len(providers) == 0 {
			continue
		}
		allExplicitNonImage := true
		for _, provider := range providers {
			info := modelRegistry.GetModelInfo(cand, provider)
			if isGeminiImageCapableModelInfo(info) {
				return true
			}
			if info != nil && len(info.SupportedOutputModalities) == 0 && strings.TrimSpace(info.MetadataModelID) != "" {
				switch strings.ToLower(strings.TrimSpace(info.Type)) {
				case "gemini", "vertex", "aistudio", "antigravity", "gemini-cli":
					if lookupGeminiImageStaticModel(info.MetadataModelID) {
						return true
					}
				}
			}
			if info == nil || len(info.SupportedOutputModalities) == 0 {
				allExplicitNonImage = false
			}
		}
		if allExplicitNonImage && strings.Contains(cand, "/") {
			vetoedExactPrefixed = true
		}
	}
	if vetoedExactPrefixed {
		return false
	}
	for _, cand := range candidates {
		if lookupGeminiImageStaticModel(cand) {
			return true
		}
	}
	return false
}

// AllowsResponsesImageGenerationToolChoice reports whether tool_choice permits
// executing an image_generation tool declared in tools[].
func AllowsResponsesImageGenerationToolChoice(root ojson.Result) bool {
	toolChoice := root.Get("tool_choice")
	if !toolChoice.Exists() || toolChoice.Type == ojson.Null {
		return true
	}
	if toolChoice.Type == ojson.String {
		switch strings.ToLower(strings.TrimSpace(toolChoice.String())) {
		case "", "auto", "required":
			return true
		default:
			return false
		}
	}
	if toolChoice.IsObject() {
		switch strings.ToLower(strings.TrimSpace(toolChoice.Get("type").String())) {
		case "", "auto", "required", "image_generation":
			return true
		case "allowed_tools":
			tools := toolChoice.Get("tools")
			if tools.IsArray() {
				for _, t := range tools.Array() {
					if strings.EqualFold(strings.TrimSpace(t.Get("type").String()), "image_generation") {
						return true
					}
				}
			}
			return false
		default:
			return false
		}
	}
	return false
}

func extractExplicitMaskURL(maskObj ojson.Result) (string, bool) {
	if maskObj.Type == ojson.String {
		urlStr := strings.TrimSpace(maskObj.String())
		return urlStr, urlStr != ""
	}
	if !maskObj.IsObject() {
		return "", false
	}
	imgURL := maskObj.Get("image_url")
	if !imgURL.Exists() {
		return "", false
	}
	if imgURL.Type == ojson.String {
		urlStr := strings.TrimSpace(imgURL.String())
		return urlStr, urlStr != ""
	}
	if imgURL.IsObject() {
		nested := imgURL.Get("url")
		if nested.Exists() && nested.Type == ojson.String {
			urlStr := strings.TrimSpace(nested.String())
			return urlStr, urlStr != ""
		}
	}
	return "", false
}

func isValidBase64MaskData(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if _, errDec := base64.StdEncoding.DecodeString(s); errDec == nil {
		return true
	}
	if _, errDec := base64.RawStdEncoding.DecodeString(s); errDec == nil {
		return true
	}
	return false
}

func openAIResponsesImageMaskPart(tool ojson.Result) ([]byte, error) {
	maskObj := tool.Get("input_image_mask")
	if !maskObj.Exists() || maskObj.Type == ojson.Null {
		return nil, nil
	}
	if maskObj.IsObject() && maskObj.Get("file_id").Exists() {
		return nil, &translatorcommon.UnsupportedPartError{Type: "input_image_mask.file_id"}
	}
	maskURL, okURL := extractExplicitMaskURL(maskObj)
	if !okURL {
		return nil, &translatorcommon.UnsupportedPartError{Type: "input_image_mask"}
	}
	if isRemoteURL(maskURL) {
		parsed, errParse := url.Parse(maskURL)
		if errParse != nil || parsed.Host == "" {
			return nil, &translatorcommon.UnsupportedPartError{Type: "input_image_mask"}
		}
	} else if isDataURL(maskURL) {
		_, data := parseOpenAIResponsesDataURL(maskURL)
		if !isValidBase64MaskData(data) {
			return nil, &translatorcommon.UnsupportedPartError{Type: "input_image_mask"}
		}
	} else if !isValidBase64MaskData(maskURL) {
		return nil, &translatorcommon.UnsupportedPartError{Type: "input_image_mask"}
	}
	blockDoc := ojson.NewDocString(`{"type":"input_image","image_url":""}`)
	_ = blockDoc.Set("image_url", maskURL)
	if maskObj.IsObject() {
		if mt := maskObj.Get("mime_type"); mt.Exists() && mt.Type == ojson.String && strings.TrimSpace(mt.String()) != "" {
			_ = blockDoc.Set("mime_type", strings.TrimSpace(mt.String()))
		}
	}
	partBytes, ok := openAIResponsesPartFromBlock(util.ParseGJSONBytesNoCopy(blockDoc.Bytes()))
	if !ok || len(partBytes) == 0 {
		return nil, &translatorcommon.UnsupportedPartError{Type: "input_image_mask"}
	}
	partDoc := ojson.NewDoc(partBytes)
	_ = partDoc.Set("imageMetadata.referenceType", "MASK")
	return partDoc.Bytes(), nil
}

func isGeminiImageMediaPart(part ojson.Result) bool {
	for _, path := range []string{"inline_data", "inlineData", "file_data", "fileData"} {
		media := part.Get(path)
		if !media.Exists() || !media.IsObject() {
			continue
		}
		mt := strings.ToLower(strings.TrimSpace(firstNonEmpty(media.Get("mime_type").String(), media.Get("mimeType").String())))
		if mt == "" || strings.HasPrefix(mt, "image/") {
			return true
		}
	}
	return false
}

func appendMaskPartToGeminiUserContents(contentItems [][]byte, maskPart []byte) ([][]byte, bool) {
	lastUserIdx := -1
	baseContentIdx := -1
	basePartIdx := -1
	var basePartRaw []byte
	for i := len(contentItems) - 1; i >= 0; i-- {
		item := util.ParseGJSONBytesNoCopy(contentItems[i])
		if !strings.EqualFold(strings.TrimSpace(item.Get("role").String()), "user") {
			continue
		}
		if lastUserIdx < 0 {
			lastUserIdx = i
		}
		parts := item.Get("parts").Array()
		// Select the first input image in the most recent user turn containing images.
		for idx, p := range parts {
			if isGeminiImageMediaPart(p) && !p.Get("imageMetadata.referenceType").Exists() {
				baseContentIdx = i
				basePartIdx = idx
				basePartRaw = []byte(p.Raw)
				break
			}
		}
		if baseContentIdx >= 0 {
			break
		}
	}
	if baseContentIdx < 0 || lastUserIdx < 0 {
		return contentItems, false
	}
	if baseContentIdx == lastUserIdx {
		baseDoc := ojson.NewDoc(contentItems[baseContentIdx])
		_ = baseDoc.Set(fmt.Sprintf("parts.%d.imageMetadata.referenceType", basePartIdx), "BASE_IMAGE")
		_ = baseDoc.SetRawBytes("parts.-1", maskPart)
		contentItems[baseContentIdx] = baseDoc.Bytes()
		return contentItems, true
	}
	// Keep historical turn untouched and copy the selected base image into the
	// active edit turn alongside the binary mask so BASE_IMAGE and MASK stay paired.
	clonedBaseDoc := ojson.NewDoc(basePartRaw)
	_ = clonedBaseDoc.Set("imageMetadata.referenceType", "BASE_IMAGE")
	lastDoc := ojson.NewDoc(contentItems[lastUserIdx])
	_ = lastDoc.SetRawBytes("parts.-1", clonedBaseDoc.Bytes())
	_ = lastDoc.SetRawBytes("parts.-1", maskPart)
	contentItems[lastUserIdx] = lastDoc.Bytes()
	return contentItems, true
}

func geminiContent(role string, parts [][]byte) []byte {
	contentDoc := ojson.NewDocString(`{"role":"","parts":[]}`)
	_ = contentDoc.Set("role", role)
	_ = contentDoc.SetRawBytes("parts", translatorcommon.JoinRawArray(parts))
	return contentDoc.Bytes()
}

func coalesceAdjacentOpenAIResponsesModelContents(contents [][]byte) [][]byte {
	coalesced := make([][]byte, 0, len(contents))
	for _, content := range contents {
		contentResult := util.ParseGJSONBytesNoCopy(content)
		if !strings.EqualFold(strings.TrimSpace(contentResult.Get("role").String()), "model") || len(coalesced) == 0 {
			coalesced = append(coalesced, content)
			continue
		}
		lastIndex := len(coalesced) - 1
		lastResult := util.ParseGJSONBytesNoCopy(coalesced[lastIndex])
		if !strings.EqualFold(strings.TrimSpace(lastResult.Get("role").String()), "model") {
			coalesced = append(coalesced, content)
			continue
		}
		merged := coalesced[lastIndex]
		parts := contentResult.Get("parts")
		if !parts.IsArray() {
			coalesced = append(coalesced, content)
			continue
		}
		var extraParts [][]byte
		parts.ForEach(func(_, part ojson.Result) bool {
			extraParts = append(extraParts, []byte(part.Raw))
			return true
		})
		if len(extraParts) > 0 {
			var existingParts [][]byte
			ojson.GetBytesNoCopy(merged, "parts").ForEach(func(_, p ojson.Result) bool {
				existingParts = append(existingParts, []byte(p.Raw))
				return true
			})
			merged = translatorcommon.SetRawArrayItems(merged, "parts", append(existingParts, extraParts...))
		}
		coalesced[lastIndex] = merged
	}
	return coalesced
}

func geminiSystemInstruction(parts [][]byte) []byte {
	systemInstruction := []byte(`{"parts":[]}`)
	systemInstruction, _ = ojson.SetRawBytes(systemInstruction, "parts", translatorcommon.JoinRawArray(parts))
	return systemInstruction
}

func stripTrailingOpenAIResponsesModelPrefill(payload []byte) []byte {
	contents := ojson.GetBytesNoCopy(payload, "contents")
	if !contents.IsArray() {
		return payload
	}
	contentArray := contents.Array()
	if len(contentArray) == 0 || !shouldStripTrailingOpenAIResponsesModelPrefill(contentArray[len(contentArray)-1]) {
		return payload
	}
	items := make([][]byte, 0, len(contentArray)-1)
	for _, content := range contentArray[:len(contentArray)-1] {
		items = append(items, []byte(content.Raw))
	}
	if len(items) == 0 {
		updated, errSet := ojson.SetRawBytes(payload, "contents", []byte("[]"))
		if errSet == nil {
			return updated
		}
		return payload
	}
	return translatorcommon.SetRawArrayItems(payload, "contents", items)
}

func shouldStripTrailingOpenAIResponsesModelPrefill(lastContent ojson.Result) bool {
	if lastContent.Get("role").String() != "model" {
		return false
	}
	parts := lastContent.Get("parts")
	if !parts.IsArray() {
		return false
	}
	for _, part := range parts.Array() {
		if part.Get("thought").Bool() || part.Get("functionCall").Exists() || strings.TrimSpace(part.Get("thoughtSignature").String()) != "" {
			return false
		}
	}
	return true
}

func isTrailingOpenAIResponsesAssistantPrefill(items []ojson.Result, assistantIndex int) bool {
	if assistantIndex < 0 || assistantIndex >= len(items) {
		return false
	}
	for j := assistantIndex + 1; j < len(items); j++ {
		itemType := items[j].Get("type").String()
		itemRole := items[j].Get("role").String()
		if itemType == "" && itemRole != "" {
			itemType = "message"
		}
		switch itemType {
		case "reasoning", "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output":
			return false
		case "message":
			if strings.EqualFold(itemRole, "system") || strings.EqualFold(itemRole, "developer") {
				continue
			}
			return false
		}
	}
	_, ok := openAIResponsesAssistantVisibleText(items[assistantIndex])
	return ok
}

func openAIResponsesAssistantVisibleText(item ojson.Result) (string, bool) {
	itemType := item.Get("type").String()
	itemRole := item.Get("role").String()
	if itemType == "" && itemRole != "" {
		itemType = "message"
	}
	if itemType != "message" {
		return "", false
	}

	content := item.Get("content")
	if !content.Exists() {
		return "", false
	}
	if content.Type == ojson.String {
		switch strings.ToLower(strings.TrimSpace(itemRole)) {
		case "assistant", "model":
			return content.String(), true
		default:
			return "", false
		}
	}
	if !content.IsArray() {
		return "", false
	}

	var textParts []string
	hasOutputText := false
	content.ForEach(func(_, contentItem ojson.Result) bool {
		contentType := contentItem.Get("type").String()
		if contentType == "" {
			contentType = "input_text"
		}
		if contentType != "output_text" {
			return true
		}
		hasOutputText = true
		textParts = append(textParts, contentItem.Get("text").String())
		return true
	})
	if !hasOutputText {
		return "", false
	}
	// output_text marks model-visible content even when message.role is "user".
	return strings.Join(textParts, "\n"), true
}

func isOpenAIResponsesToolCall(item ojson.Result) bool {
	t := item.Get("type").String()
	return t == "function_call" || t == "custom_tool_call"
}

func isOpenAIResponsesToolOutput(item ojson.Result) bool {
	t := item.Get("type").String()
	return t == "function_call_output" || t == "custom_tool_call_output"
}

func pairOpenAIResponsesReasoningWithFunctionCalls(items []ojson.Result) []ojson.Result {
	isDetachedCarrier := isOpenAIResponsesDetachedCarrier
	postCallSignature := make(map[int]string)
	postCallCarrier := make(map[int]bool)
	consumedPostCallCarrier := make(map[int]bool)
	for groupStart := 0; groupStart < len(items); {
		if !isOpenAIResponsesToolCall(items[groupStart]) && !isDetachedCarrier(items[groupStart]) {
			groupStart++
			continue
		}
		groupEnd := groupStart
		hasFunctionCall := false
		for groupEnd < len(items) && (isOpenAIResponsesToolCall(items[groupEnd]) || isDetachedCarrier(items[groupEnd])) {
			hasFunctionCall = hasFunctionCall || isOpenAIResponsesToolCall(items[groupEnd])
			groupEnd++
		}
		if !hasFunctionCall || groupEnd >= len(items) || !isOpenAIResponsesToolOutput(items[groupEnd]) {
			groupStart = groupEnd
			continue
		}
		outputEnd := groupEnd
		for outputEnd < len(items) && isOpenAIResponsesToolOutput(items[outputEnd]) {
			outputEnd++
		}
		// A run beginning with a carrier uses leading-carrier semantics. A run
		// beginning with a call uses post-call semantics. This preserves both
		// carrier,call,carrier,call and call,carrier,call,carrier histories.
		if isOpenAIResponsesToolCall(items[groupStart]) {
			for callIndex := groupStart; callIndex < groupEnd; callIndex++ {
				item := items[callIndex]
				if !isOpenAIResponsesToolCall(item) || strings.TrimSpace(item.Get("_cpa_reasoning_signature").String()) != "" || callIndex+1 >= groupEnd || !isDetachedCarrier(items[callIndex+1]) {
					continue
				}
				carrierDirection := geminiResponsesCarrierDirection(items[callIndex+1])
				carrierTarget := geminiResponsesCarrierTarget(items[callIndex+1])
				if carrierDirection != "" && (carrierDirection != geminiResponsesCarrierPrevious || (carrierTarget != geminiResponsesCarrierFunction && carrierTarget != geminiResponsesCarrierAny)) {
					continue
				}
				carrierEnd := callIndex + 1
				for carrierEnd < groupEnd && isDetachedCarrier(items[carrierEnd]) {
					postCallCarrier[carrierEnd] = true
					carrierEnd++
				}
				callID := extractOpenAIResponsesCallID(item)
				if callID == "" {
					continue
				}
				for outputIndex := groupEnd; outputIndex < outputEnd; outputIndex++ {
					if extractOpenAIResponsesCallID(items[outputIndex]) == callID {
						postCallSignature[callIndex] = strings.TrimSpace(items[callIndex+1].Get("encrypted_content").String())
						consumedPostCallCarrier[callIndex+1] = true
						break
					}
				}
			}
		}
		groupStart = outputEnd
	}

	paired := make([]ojson.Result, 0, len(items))
	for index := 0; index < len(items); index++ {
		item := items[index]
		if signature := postCallSignature[index]; signature != "" {
			functionCall := []byte(item.Raw)
			functionCall, _ = ojson.SetBytes(functionCall, "_cpa_reasoning_signature", signature)
			paired = append(paired, util.ParseGJSONBytesNoCopy(functionCall))
			continue
		}
		if consumedPostCallCarrier[index] {
			continue
		}
		carrierDirection := geminiResponsesCarrierDirection(item)
		carrierTarget := geminiResponsesCarrierTarget(item)
		canBindFollowingCall := carrierDirection == "" || (carrierDirection == geminiResponsesCarrierNext && (carrierTarget == geminiResponsesCarrierFunction || carrierTarget == geminiResponsesCarrierAny))
		if item.Get("type").String() == "reasoning" && !postCallCarrier[index] && canBindFollowingCall && !strings.Contains(item.Get("id").String(), "_detached_after_") && index+1 < len(items) && isOpenAIResponsesToolCall(items[index+1]) {
			rawSignature := strings.TrimSpace(item.Get("encrypted_content").String())
			if rawSignature != "" {
				fcDoc := ojson.NewDocString(items[index+1].Raw)
				_ = fcDoc.Set("_cpa_reasoning_signature", rawSignature)
				if summary := item.Get("summary.0.text").String(); summary != "" {
					_ = fcDoc.Set("_cpa_reasoning_summary", summary)
				}
				paired = append(paired, util.ParseGJSONBytesNoCopy(fcDoc.Bytes()))
				index++
				continue
			}
		}
		paired = append(paired, item)
	}
	return paired
}

func reorderOpenAIResponsesDetachedReasoning(items []ojson.Result) []ojson.Result {
	reordered := make([]ojson.Result, 0, len(items))
	for itemIndex, item := range items {
		isReasoningCarrier := isOpenAIResponsesDetachedCarrier(item)
		markedDetached := strings.Contains(item.Get("id").String(), "_detached_after_")
		if isReasoningCarrier && len(reordered) > 0 {
			previous := reordered[len(reordered)-1]
			previousType := previous.Get("type").String()
			if previousType == "" && previous.Get("role").String() != "" {
				previousType = "message"
			}
			isAssistantMessage := false
			if previousType == "message" {
				_, isAssistantMessage = openAIResponsesAssistantVisibleText(previous)
			}

			direction := geminiResponsesCarrierDirection(item)
			targetKind := geminiResponsesCarrierTarget(item)
			if direction != "" {
				alreadyPairedText := false
				alreadyPairedFunction := false
				if len(reordered) > 1 {
					prior := reordered[len(reordered)-2]
					priorDirection := geminiResponsesCarrierDirection(prior)
					priorTarget := geminiResponsesCarrierTarget(prior)
					priorBindsFollowing := isOpenAIResponsesDetachedCarrier(prior) && (priorDirection == geminiResponsesCarrierNext || priorDirection == geminiResponsesCarrierPrevious)
					alreadyPairedText = priorBindsFollowing && (priorTarget == geminiResponsesCarrierText || priorTarget == geminiResponsesCarrierAny)
					alreadyPairedFunction = priorBindsFollowing && (priorTarget == geminiResponsesCarrierFunction || priorTarget == geminiResponsesCarrierAny)
				}
				bindPreviousMessage := direction == geminiResponsesCarrierPrevious && (targetKind == geminiResponsesCarrierText || targetKind == geminiResponsesCarrierAny) && isAssistantMessage && !alreadyPairedText
				bindPreviousFunction := direction == geminiResponsesCarrierPrevious && (targetKind == geminiResponsesCarrierFunction || targetKind == geminiResponsesCarrierAny) && (previousType == "function_call" || previousType == "custom_tool_call") && strings.TrimSpace(previous.Get("_cpa_reasoning_signature").String()) == "" && !alreadyPairedFunction
				if bindPreviousMessage || bindPreviousFunction {
					movedItemJSON, _ := ojson.SetBytes([]byte(item.Raw), geminiResponsesCarrierDirectionField, geminiResponsesCarrierNext)
					reordered[len(reordered)-1] = util.ParseGJSONBytesNoCopy(movedItemJSON)
					reordered = append(reordered, previous)
					continue
				}
				reordered = append(reordered, item)
				continue
			}

			if isAssistantMessage && !markedDetached && itemIndex+1 < len(items) {
				_, nextIsAssistantMessage := openAIResponsesAssistantVisibleText(items[itemIndex+1])
				isAssistantMessage = !nextIsAssistantMessage
			}
			alreadyPaired := false
			if len(reordered) > 1 {
				prior := reordered[len(reordered)-2]
				alreadyPaired = isOpenAIResponsesDetachedCarrier(prior) && strings.Contains(prior.Get("id").String(), "_detached_after_")
			}
			if !alreadyPaired && (isAssistantMessage || (markedDetached && (previousType == "function_call" || previousType == "custom_tool_call") && strings.TrimSpace(previous.Get("_cpa_reasoning_signature").String()) == "")) {
				reordered[len(reordered)-1] = item
				reordered = append(reordered, previous)
				continue
			}
		}
		reordered = append(reordered, item)
	}
	return reordered
}

func buildOpenAIResponsesFunctionCallPart(item ojson.Result, signature string, forwardMap map[string]string) []byte {
	name := item.Get("name").String()
	if ns := item.Get("namespace").String(); ns != "" {
		name = util.QualifyResponsesNamespaceToolName(ns, name)
	}
	name = util.MapResponsesToolName(forwardMap, name)
	fcDoc := ojson.NewDocString(`{"functionCall":{"name":"","args":{}}}`)
	_ = fcDoc.Set("functionCall.name", name)
	_ = fcDoc.Set("thoughtSignature", signature)
	_ = fcDoc.Set("functionCall.id", extractOpenAIResponsesCallID(item))

	if item.Get("type").String() == "custom_tool_call" {
		inputVal := item.Get("input")
		if inputVal.Exists() {
			if inputVal.Type == ojson.String {
				_ = fcDoc.Set("functionCall.args.input", inputVal.String())
			} else {
				_ = fcDoc.SetRaw("functionCall.args.input", inputVal.Raw)
			}
		} else {
			_ = fcDoc.Set("functionCall.args.input", "")
		}
	} else {
		arguments := strings.TrimSpace(item.Get("arguments").String())
		if arguments != "" {
			if ojson.Valid(arguments) && ojson.Parse(arguments).IsObject() {
				_ = fcDoc.SetRaw("functionCall.args", arguments)
			} else {
				_ = fcDoc.Set("functionCall.args.arguments", arguments)
			}
		}
	}
	return fcDoc.Bytes()
}

func geminiResponsesInlineDataPart(mimeType, data string) []byte {
	partDoc := ojson.NewDocString(`{"inline_data":{"mime_type":"","data":""}}`)
	_ = partDoc.Set("inline_data.mime_type", mimeType)
	_ = partDoc.Set("inline_data.data", data)
	return partDoc.Bytes()
}

func geminiResponsesFileDataPart(mimeType, fileURI string) []byte {
	partDoc := ojson.NewDocString(`{"file_data":{"mime_type":"","file_uri":""}}`)
	_ = partDoc.Set("file_data.mime_type", mimeType)
	_ = partDoc.Set("file_data.file_uri", fileURI)
	return partDoc.Bytes()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func isDataURL(raw string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(trimmed, "data:")
}

func isRemoteURL(u string) bool {
	lower := strings.ToLower(strings.TrimSpace(u))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "gs://")
}

func isGenericMIME(mimeType string) bool {
	m := strings.ToLower(strings.TrimSpace(mimeType))
	return m == "" || m == "application/octet-stream" || m == "binary/octet-stream"
}

func firstNonGenericFormat(values ...string) string {
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v != "" && !isGenericMIME(v) {
			return v
		}
	}
	return ""
}

func parseOpenAIResponsesDataURL(rawURL string) (string, string) {
	trimmedRaw := strings.TrimSpace(rawURL)
	if len(trimmedRaw) < 5 || !strings.EqualFold(trimmedRaw[:5], "data:") {
		return "", ""
	}
	trimmed := trimmedRaw[5:]
	metadata, payload, found := strings.Cut(trimmed, ",")
	if !found || strings.TrimSpace(payload) == "" {
		return "", ""
	}
	payload = strings.TrimSpace(payload)
	fields := strings.Split(metadata, ";")
	mimeType := strings.TrimSpace(fields[0])
	isBase64 := false
	for _, field := range fields[1:] {
		if strings.EqualFold(strings.TrimSpace(field), "base64") {
			isBase64 = true
			break
		}
	}
	if !isBase64 {
		return "", ""
	}
	if _, errDecode := base64.StdEncoding.DecodeString(payload); errDecode != nil {
		if _, errRaw := base64.RawStdEncoding.DecodeString(payload); errRaw != nil {
			return "", ""
		}
	}
	return mimeType, payload
}

func isResponsesContentPartType(itemType string) bool {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "input_text", "output_text", "text",
		"input_image", "image_url", "image",
		"input_audio", "audio",
		"input_video", "video_url", "video",
		"input_file", "file":
		return true
	default:
		return false
	}
}

// isResponsesAttachmentPartType reports the content part types that carry a
// file, image, audio or video rather than text.
func isResponsesAttachmentPartType(itemType string) bool {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "input_image", "image_url", "image",
		"input_audio", "audio",
		"input_video", "video_url", "video",
		"input_file", "file":
		return true
	default:
		return false
	}
}

func openAIResponsesAudioMimeType(audioFormat string) string {
	audioFormat = strings.TrimSpace(audioFormat)
	if isGenericMIME(audioFormat) {
		return "audio/wav"
	}
	if strings.Contains(audioFormat, "/") {
		return audioFormat
	}
	fLower := strings.ToLower(audioFormat)
	switch fLower {
	case "wav":
		return "audio/wav"
	case "mp3", "mpeg":
		return "audio/mpeg"
	case "ogg":
		return "audio/ogg"
	case "flac":
		return "audio/flac"
	case "aac":
		return "audio/aac"
	case "webm":
		return "audio/webm"
	case "pcm16", "pcm":
		return "audio/pcm"
	case "g711_ulaw", "g711_alaw":
		return "audio/basic"
	case "opus":
		return "audio/opus"
	case "m4a":
		return "audio/mp4"
	case "wma":
		return "audio/x-ms-wma"
	default:
		if mapped := misc.MimeTypes[fLower]; mapped != "" && strings.HasPrefix(mapped, "audio/") {
			return mapped
		}
		return "audio/wav"
	}
}

func openAIResponsesVideoMimeType(format string) string {
	format = strings.TrimSpace(format)
	if isGenericMIME(format) {
		return "video/mp4"
	}
	if strings.Contains(format, "/") {
		return format
	}
	fLower := strings.ToLower(format)
	switch fLower {
	case "mp4":
		return "video/mp4"
	case "webm":
		return "video/webm"
	case "mov", "quicktime":
		return "video/quicktime"
	case "avi", "x-msvideo":
		return "video/x-msvideo"
	case "mpeg":
		return "video/mpeg"
	case "ogg":
		return "video/ogg"
	case "mkv", "x-matroska":
		return "video/x-matroska"
	case "flv", "x-flv":
		return "video/x-flv"
	case "3gpp":
		return "video/3gpp"
	default:
		if mapped := misc.MimeTypes[fLower]; mapped != "" && strings.HasPrefix(mapped, "video/") {
			return mapped
		}
		return "video/mp4"
	}
}

func openAIResponsesAudioFromBlock(block ojson.Result) (mimeType string, data string, ok bool) {
	bType := strings.ToLower(strings.TrimSpace(block.Get("type").String()))
	if bType != "input_audio" && bType != "audio" {
		return "", "", false
	}

	filename := firstNonEmpty(block.Get("filename").String(), block.Get("file.filename").String())
	audioObj := block.Get("input_audio")
	if !audioObj.Exists() {
		audioObj = block.Get("audio")
	}
	audioFormat := firstNonGenericFormat(
		audioObj.Get("format").String(),
		audioObj.Get("mime_type").String(),
		block.Get("format").String(),
		block.Get("mime_type").String(),
	)

	// 1. Nested input_audio object (standard OpenAI Responses schema)
	audioData := audioObj.Get("data").String()

	// 2. Flat data
	if audioData == "" {
		audioData = block.Get("data").String()
	}

	// 3. audio_url / url
	if audioData == "" {
		audioURL := firstNonEmpty(
			block.Get("audio_url.url").String(),
			block.Get("audio_url").String(),
			block.Get("url").String(),
		)
		if audioURL != "" {
			if isDataURL(audioURL) {
				mType, d := parseOpenAIResponsesDataURL(audioURL)
				if d != "" {
					if isGenericMIME(mType) {
						if audioFormat != "" && !isGenericMIME(audioFormat) {
							mType = openAIResponsesAudioMimeType(audioFormat)
						} else if filename != "" {
							mType = openAIResponsesAudioMimeType(strings.TrimPrefix(filepath.Ext(filename), "."))
						} else {
							mType = "audio/wav"
						}
					}
					return mType, d, true
				}
				return "", "", false
			} else if !isRemoteURL(audioURL) {
				mType := openAIResponsesAudioMimeType(audioFormat)
				if isGenericMIME(audioFormat) && filename != "" {
					mType = openAIResponsesAudioMimeType(strings.TrimPrefix(filepath.Ext(filename), "."))
				}
				return mType, audioURL, true
			}
		}
	}

	// 4. Source object (base64)
	if audioData == "" && block.Get("source.type").String() == "base64" {
		audioData = block.Get("source.data").String()
		if audioFormat == "" {
			audioFormat = block.Get("source.media_type").String()
		}
	}

	if audioData == "" {
		return "", "", false
	}

	if isDataURL(audioData) {
		mType, d := parseOpenAIResponsesDataURL(audioData)
		if d != "" {
			if isGenericMIME(mType) {
				if audioFormat != "" && !isGenericMIME(audioFormat) {
					mType = openAIResponsesAudioMimeType(audioFormat)
				} else if filename != "" {
					mType = openAIResponsesAudioMimeType(strings.TrimPrefix(filepath.Ext(filename), "."))
				} else {
					mType = "audio/wav"
				}
			}
			return mType, d, true
		}
		return "", "", false
	}

	mType := openAIResponsesAudioMimeType(audioFormat)
	if isGenericMIME(audioFormat) && filename != "" {
		mType = openAIResponsesAudioMimeType(strings.TrimPrefix(filepath.Ext(filename), "."))
	}
	return mType, audioData, true
}

func openAIResponsesVideoFromBlock(block ojson.Result) (mimeType string, data string, ok bool) {
	bType := strings.ToLower(strings.TrimSpace(block.Get("type").String()))
	if bType != "input_video" && bType != "video_url" && bType != "video" {
		return "", "", false
	}

	filename := firstNonEmpty(block.Get("filename").String(), block.Get("file.filename").String())
	videoObj := block.Get("input_video")
	if !videoObj.Exists() {
		videoObj = block.Get("video")
	}
	format := firstNonGenericFormat(
		videoObj.Get("format").String(),
		videoObj.Get("mime_type").String(),
		block.Get("format").String(),
		block.Get("mime_type").String(),
	)

	// 1. video_url (string or { "url": "..." }) or url
	videoURL := firstNonEmpty(
		block.Get("video_url.url").String(),
		block.Get("video_url").String(),
		block.Get("url").String(),
	)
	if videoURL != "" {
		if isDataURL(videoURL) {
			mType, d := parseOpenAIResponsesDataURL(videoURL)
			if d != "" {
				if isGenericMIME(mType) {
					if format != "" && !isGenericMIME(format) {
						mType = openAIResponsesVideoMimeType(format)
					} else if filename != "" {
						mType = openAIResponsesVideoMimeType(strings.TrimPrefix(filepath.Ext(filename), "."))
					} else {
						mType = "video/mp4"
					}
				}
				return mType, d, true
			}
			return "", "", false
		} else if !isRemoteURL(videoURL) {
			mType := openAIResponsesVideoMimeType(format)
			if isGenericMIME(format) && filename != "" {
				mType = openAIResponsesVideoMimeType(strings.TrimPrefix(filepath.Ext(filename), "."))
			}
			return mType, videoURL, true
		}
	}

	// 2. Nested input_video or video object data
	videoData := videoObj.Get("data").String()

	// 3. Flat data
	if videoData == "" {
		videoData = block.Get("data").String()
	}

	// 4. Source object (base64)
	if videoData == "" && block.Get("source.type").String() == "base64" {
		videoData = block.Get("source.data").String()
		if format == "" {
			format = block.Get("source.media_type").String()
		}
	}

	if videoData == "" {
		return "", "", false
	}

	if isDataURL(videoData) {
		mType, d := parseOpenAIResponsesDataURL(videoData)
		if d != "" {
			if isGenericMIME(mType) {
				if format != "" && !isGenericMIME(format) {
					mType = openAIResponsesVideoMimeType(format)
				} else if filename != "" {
					mType = openAIResponsesVideoMimeType(strings.TrimPrefix(filepath.Ext(filename), "."))
				} else {
					mType = "video/mp4"
				}
			}
			return mType, d, true
		}
		return "", "", false
	}

	mType := openAIResponsesVideoMimeType(format)
	if isGenericMIME(format) && filename != "" {
		mType = openAIResponsesVideoMimeType(strings.TrimPrefix(filepath.Ext(filename), "."))
	}
	return mType, videoData, true
}

func normalizeFormatToMIME(format string) string {
	format = strings.TrimSpace(format)
	if format == "" || isGenericMIME(format) {
		return ""
	}
	if strings.Contains(format, "/") {
		return format
	}
	fLower := strings.ToLower(format)
	if fLower == "jpg" || fLower == "jpeg" {
		return "image/jpeg"
	}
	if fLower == "wav" {
		return "audio/wav"
	}
	if fLower == "mp3" {
		return "audio/mpeg"
	}
	if fLower == "mp4" {
		return "video/mp4"
	}
	if fLower == "webm" {
		return "video/webm"
	}
	if fLower == "pdf" {
		return "application/pdf"
	}
	if mapped := misc.MimeTypes[fLower]; mapped != "" {
		return mapped
	}
	return ""
}

func openAIResponsesFileFromBlock(block ojson.Result) (mimeType string, data string, ok bool) {
	bType := strings.ToLower(strings.TrimSpace(block.Get("type").String()))
	if bType != "input_file" && bType != "file" {
		return "", "", false
	}

	filename := firstNonEmpty(block.Get("filename").String(), block.Get("file.filename").String())
	fileData := firstNonEmpty(
		block.Get("file_data").String(),
		block.Get("file.file_data").String(),
		block.Get("data").String(),
	)
	if fileData == "" {
		fileURL := firstNonEmpty(
			block.Get("file_url.url").String(),
			block.Get("file_url").String(),
			block.Get("file.file_url").String(),
			block.Get("url").String(),
		)
		if isDataURL(fileURL) {
			fileData = fileURL
		}
	}

	fileObj := block.Get("file")
	fallbackMIME := firstNonGenericFormat(
		block.Get("mime_type").String(),
		fileObj.Get("mime_type").String(),
		block.Get("format").String(),
		fileObj.Get("format").String(),
	)
	if fallbackMIME != "" {
		fallbackMIME = normalizeFormatToMIME(fallbackMIME)
	}
	if isGenericMIME(fallbackMIME) && filename != "" {
		ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
		if ext != "" {
			fallbackMIME = normalizeFormatToMIME(ext)
		}
	}

	if isDataURL(fileData) {
		mType, d := parseOpenAIResponsesDataURL(fileData)
		if d != "" {
			if isGenericMIME(mType) && fallbackMIME != "" {
				mType = fallbackMIME
			}
			if isGenericMIME(mType) && filename != "" {
				ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
				if ext != "" {
					if norm := normalizeFormatToMIME(ext); norm != "" {
						mType = norm
					}
				}
			}
			if isGenericMIME(mType) {
				mType = "application/octet-stream"
			}
			return mType, d, true
		}
		return "", "", false
	}

	return translatorcommon.NormalizeOpenAIFileData(filename, fallbackMIME, fileData)
}

func openAIResponsesMediaFromBlock(block ojson.Result) (mimeType string, data string, ok bool) {
	if mType, d, ok := openAIResponsesImageFromBlock(block); ok {
		return mType, d, true
	}
	if mType, d, ok := openAIResponsesAudioFromBlock(block); ok {
		return mType, d, true
	}
	if mType, d, ok := openAIResponsesVideoFromBlock(block); ok {
		return mType, d, true
	}
	if mType, d, ok := openAIResponsesFileFromBlock(block); ok {
		return mType, d, true
	}
	return "", "", false
}

func openAIResponsesPartFromBlock(block ojson.Result) ([]byte, bool) {
	bType := strings.ToLower(strings.TrimSpace(block.Get("type").String()))

	// 1. Check for remote URLs (http://, https://, gs://)
	rawURL := firstNonEmpty(
		block.Get("video_url.url").String(),
		block.Get("video_url").String(),
		block.Get("audio_url.url").String(),
		block.Get("audio_url").String(),
		block.Get("image_url.url").String(),
		block.Get("image_url").String(),
		block.Get("file_url.url").String(),
		block.Get("file_url").String(),
		block.Get("file.file_url").String(),
		block.Get("url").String(),
	)
	if isRemoteURL(rawURL) {
		filename := firstNonEmpty(block.Get("filename").String(), block.Get("file.filename").String())
		if filename == "" {
			if parsed, errParse := url.Parse(rawURL); errParse == nil {
				filename = filepath.Base(parsed.Path)
			}
		}
		format := firstNonGenericFormat(
			block.Get("format").String(),
			block.Get("mime_type").String(),
			block.Get("input_video.format").String(),
			block.Get("input_video.mime_type").String(),
			block.Get("video.format").String(),
			block.Get("video.mime_type").String(),
			block.Get("input_audio.format").String(),
			block.Get("input_audio.mime_type").String(),
			block.Get("audio.format").String(),
			block.Get("audio.mime_type").String(),
			block.Get("input_image.format").String(),
			block.Get("input_image.mime_type").String(),
			block.Get("image.format").String(),
			block.Get("image.mime_type").String(),
			block.Get("file.format").String(),
			block.Get("file.mime_type").String(),
		)
		var mimeType string
		switch bType {
		case "input_video", "video_url", "video":
			if format != "" && !isGenericMIME(format) {
				mimeType = openAIResponsesVideoMimeType(format)
			} else if filename != "" {
				ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
				if ext != "" {
					mimeType = openAIResponsesVideoMimeType(ext)
				}
			}
			if isGenericMIME(mimeType) {
				mimeType = "video/mp4"
			}
		case "input_audio", "audio":
			if format != "" && !isGenericMIME(format) {
				mimeType = openAIResponsesAudioMimeType(format)
			} else if filename != "" {
				ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
				if ext != "" {
					mimeType = openAIResponsesAudioMimeType(ext)
				}
			}
			if isGenericMIME(mimeType) {
				mimeType = "audio/wav"
			}
		case "input_image", "image_url", "image":
			mimeType = openAIResponsesImageMimeType(format, filename)
		default:
			if format != "" {
				mimeType = normalizeFormatToMIME(format)
			}
			if isGenericMIME(mimeType) && filename != "" {
				ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
				if ext != "" {
					mimeType = normalizeFormatToMIME(ext)
				}
			}
			if isGenericMIME(mimeType) {
				mimeType = "application/octet-stream"
			}
		}
		return geminiResponsesFileDataPart(mimeType, rawURL), true
	}

	// 2. Check for inline base64 or data URL
	if mimeType, data, ok := openAIResponsesMediaFromBlock(block); ok {
		return geminiResponsesInlineDataPart(mimeType, data), true
	}

	return nil, false
}

func openAIResponsesImageMimeType(format, filename string) string {
	format = strings.TrimSpace(format)
	if format != "" && !isGenericMIME(format) {
		if strings.Contains(format, "/") {
			return format
		}
		fLower := strings.ToLower(format)
		if fLower == "jpg" || fLower == "jpeg" {
			return "image/jpeg"
		}
		if mapped := misc.MimeTypes[fLower]; mapped != "" {
			return mapped
		}
		return "image/" + format
	}
	if filename != "" {
		ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
		if ext == "jpg" || ext == "jpeg" {
			return "image/jpeg"
		}
		if ext != "" {
			if mapped := misc.MimeTypes[ext]; mapped != "" {
				return mapped
			}
		}
	}
	return "image/png"
}

func openAIResponsesImageFromBlock(block ojson.Result) (mimeType string, data string, ok bool) {
	blockType := strings.ToLower(strings.TrimSpace(block.Get("type").String()))
	switch blockType {
	case "input_image", "image_url", "image":
		format := firstNonGenericFormat(
			block.Get("format").String(),
			block.Get("mime_type").String(),
			block.Get("input_image.format").String(),
			block.Get("input_image.mime_type").String(),
			block.Get("image.format").String(),
			block.Get("image.mime_type").String(),
		)
		filename := firstNonEmpty(
			block.Get("filename").String(),
			block.Get("file.filename").String(),
		)

		// 1. image_url
		imageURL := firstNonEmpty(
			block.Get("image_url.url").String(),
			block.Get("image_url").String(),
			block.Get("url").String(),
		)
		if imageURL != "" {
			if isDataURL(imageURL) {
				mType, d := parseOpenAIResponsesDataURL(imageURL)
				if d != "" {
					if isGenericMIME(mType) {
						mType = openAIResponsesImageMimeType(format, filename)
					}
					return mType, d, true
				}
				return "", "", false
			} else if !isRemoteURL(imageURL) {
				return openAIResponsesImageMimeType(format, filename), imageURL, true
			}
		}

		// 2. source object (base64)
		imageData := ""
		if block.Get("source.type").String() == "base64" {
			imageData = block.Get("source.data").String()
			if format == "" {
				format = block.Get("source.media_type").String()
			}
		}

		// 3. direct data
		if imageData == "" && block.Get("data").Exists() {
			imageData = block.Get("data").String()
		}

		if imageData == "" {
			return "", "", false
		}

		if isDataURL(imageData) {
			mType, d := parseOpenAIResponsesDataURL(imageData)
			if d != "" {
				if isGenericMIME(mType) {
					mType = openAIResponsesImageMimeType(format, filename)
				}
				return mType, d, true
			}
			return "", "", false
		}

		return openAIResponsesImageMimeType(format, filename), imageData, true
	}
	return "", "", false
}

type openAIResponsesOutputBlock struct {
	text   string
	isText bool
	raw    string
}

func parseOpenAIResponsesArrayOutput(outputResult ojson.Result) (result string, isRaw bool, images [][]byte) {
	var imageParts [][]byte
	var nonImageEntries []openAIResponsesOutputBlock
	var hasContentBlock bool
	var hasNonTextBlock bool

	outputResult.ForEach(func(_, block ojson.Result) bool {
		if mimeType, data, ok := openAIResponsesMediaFromBlock(block); ok {
			hasContentBlock = true
			imageParts = append(imageParts, geminiResponsesInlineDataPart(mimeType, data))
			return true
		}
		bType := block.Get("type").String()
		if bType == "input_text" || bType == "output_text" || bType == "text" {
			hasContentBlock = true
			nonImageEntries = append(nonImageEntries, openAIResponsesOutputBlock{
				text:   block.Get("text").String(),
				isText: true,
				raw:    block.Raw,
			})
		} else if block.Type == ojson.String {
			nonImageEntries = append(nonImageEntries, openAIResponsesOutputBlock{
				text:   block.String(),
				isText: true,
				raw:    block.Raw,
			})
		} else {
			hasNonTextBlock = true
			nonImageEntries = append(nonImageEntries, openAIResponsesOutputBlock{
				text:   block.Raw,
				isText: false,
				raw:    block.Raw,
			})
		}
		return true
	})

	if !hasContentBlock {
		return outputResult.Raw, true, nil
	}

	switch len(nonImageEntries) {
	case 0:
		return "", false, imageParts
	case 1:
		if nonImageEntries[0].isText {
			return nonImageEntries[0].text, false, imageParts
		}
		return nonImageEntries[0].raw, true, imageParts
	default:
		if !hasNonTextBlock {
			texts := make([]string, len(nonImageEntries))
			for idx, e := range nonImageEntries {
				texts[idx] = e.text
			}
			return strings.Join(texts, "\n"), false, imageParts
		}
		rawItems := make([][]byte, len(nonImageEntries))
		for idx, e := range nonImageEntries {
			rawItems[idx] = []byte(e.raw)
		}
		return string(translatorcommon.JoinRawArray(rawItems)), true, imageParts
	}
}

func extractOpenAIResponsesCallID(node ojson.Result) string {
	return translatorcommon.ExtractResponsesCallID(node)
}

func buildOpenAIResponsesSynthesizedFunctionResponsePart(callID string, functionNamesByCallID map[string]string) []byte {
	functionName := "unknown"
	if matchedName, ok := functionNamesByCallID[callID]; ok && matchedName != "" {
		functionName = matchedName
	}
	frDoc := ojson.NewDocString(`{"functionResponse":{"name":"","response":{"result":"call interrupted, no output"}}}`)
	_ = frDoc.Set("functionResponse.name", util.SanitizeFunctionName(functionName))
	if callID != "" {
		_ = frDoc.Set("functionResponse.id", callID)
	}
	return frDoc.Bytes()
}

func responsesHasMatchingOutput(items []ojson.Result, callID string) bool {
	if callID == "" {
		return false
	}
	for _, item := range items {
		typ := item.Get("type").String()
		if typ == "function_call_output" || typ == "custom_tool_call_output" {
			if extractOpenAIResponsesCallID(item) == callID {
				return true
			}
		}
	}
	return false
}

func responsesHasSubsequentTurn(items []ojson.Result) bool {
	for _, item := range items {
		typ := item.Get("type").String()
		role := item.Get("role").String()
		if typ == "message" || (typ == "" && role != "") {
			return true
		}
		if typ == "function_call" || typ == "custom_tool_call" {
			return true
		}
	}
	return false
}

func buildOpenAIResponsesStandaloneToolOutputTextParts(item ojson.Result) [][]byte {
	output := item.Get("output")
	if !output.Exists() {
		return nil
	}
	if output.IsArray() {
		var parts [][]byte
		output.ForEach(func(_, part ojson.Result) bool {
			text := part.Get("text").String()
			if strings.TrimSpace(text) == "" {
				return true
			}
			textPart := []byte(`{"text":""}`)
			textPart, _ = ojson.SetBytes(textPart, "text", text)
			parts = append(parts, textPart)
			return true
		})
		return parts
	}
	text := output.String()
	if strings.TrimSpace(text) == "" {
		return nil
	}
	textPart := []byte(`{"text":""}`)
	textPart, _ = ojson.SetBytes(textPart, "text", text)
	return [][]byte{textPart}
}

func buildOpenAIResponsesFunctionResponseParts(item ojson.Result, functionNamesByCallID map[string]string) [][]byte {
	callID := extractOpenAIResponsesCallID(item)
	functionName := "unknown"
	if matchedName, ok := functionNamesByCallID[callID]; ok {
		functionName = matchedName
	} else if name := strings.TrimSpace(item.Get("name").String()); name != "" {
		functionName = name
	}
	frDoc := ojson.NewDocString(`{"functionResponse":{"name":"","response":{}}}`)
	_ = frDoc.Set("functionResponse.name", util.SanitizeFunctionName(functionName))
	_ = frDoc.Set("functionResponse.id", callID)

	outputResult := item.Get("output")
	if outputResult.Type == ojson.String {
		str := outputResult.String()
		if str == "" || str == "null" {
			return [][]byte{frDoc.Bytes()}
		}
		// Keep it as a string instead of parsing it into JSON.
		// Parsing it as JSON, similar to reading a JSON file with readFile, may trigger an upstream 400 error.
		_ = frDoc.Set("functionResponse.response.result", str)
		return [][]byte{frDoc.Bytes()}
	}

	var imageParts [][]byte
	switch {
	case outputResult.IsArray():
		result, isRaw, images := parseOpenAIResponsesArrayOutput(outputResult)
		imageParts = images
		if isRaw {
			translatorcommon.SetGeminiFunctionResponseRawDoc(frDoc, "functionResponse.response.result", result)
		} else {
			_ = frDoc.Set("functionResponse.response.result", result)
		}
	case outputResult.IsObject():
		if mimeType, data, ok := openAIResponsesMediaFromBlock(outputResult); ok {
			imageParts = append(imageParts, geminiResponsesInlineDataPart(mimeType, data))
			_ = frDoc.Set("functionResponse.response.result", "")
		} else {
			translatorcommon.SetGeminiFunctionResponseResultDoc(frDoc, "functionResponse.response.result", outputResult)
		}
	case outputResult.Raw != "" && outputResult.Raw != "null":
		_ = frDoc.Set("functionResponse.response.result", outputResult.String())
	}

	for _, part := range imageParts {
		if inline := ojson.GetBytesNoCopy(part, "inline_data"); inline.Exists() {
			inlineDataDoc := ojson.NewDocString(`{"inlineData":{"mimeType":"","data":""}}`)
			_ = inlineDataDoc.Set("inlineData.mimeType", inline.Get("mime_type").String())
			_ = inlineDataDoc.Set("inlineData.data", inline.Get("data").String())
			_ = frDoc.SetRawBytes("functionResponse.parts.-1", inlineDataDoc.Bytes())
		} else if fileData := ojson.GetBytesNoCopy(part, "file_data"); fileData.Exists() {
			fileDataDoc := ojson.NewDocString(`{"fileData":{"mimeType":"","fileUri":""}}`)
			_ = fileDataDoc.Set("fileData.mimeType", fileData.Get("mime_type").String())
			_ = fileDataDoc.Set("fileData.fileUri", fileData.Get("file_uri").String())
			_ = frDoc.SetRawBytes("functionResponse.parts.-1", fileDataDoc.Bytes())
		}
	}
	return [][]byte{frDoc.Bytes()}
}

func collectOpenAIResponsesFunctionCallOutputs(items []ojson.Result, start int, pendingCallIDs []string) ([]ojson.Result, map[int]bool, []string) {
	var outputs []ojson.Result
	consumed := make(map[int]bool)
	pending := make(map[string]bool, len(pendingCallIDs))
	for _, callID := range pendingCallIDs {
		pending[callID] = true
	}
	for itemIndex := start; itemIndex < len(items); itemIndex++ {
		item := items[itemIndex]
		itemType := item.Get("type").String()
		if itemType == "function_call_output" || itemType == "custom_tool_call_output" {
			outputs = append(outputs, item)
			consumed[itemIndex] = true
			delete(pending, extractOpenAIResponsesCallID(item))
			continue
		}
		// Keep one parallel result turn across notices; the caller preserves the notices.
		role := item.Get("role").String()
		if len(pending) > 0 && (itemType == "message" || itemType == "") &&
			(strings.EqualFold(role, "developer") || strings.EqualFold(role, "system")) {
			continue
		}
		break
	}
	ordered, remainingPending := orderOpenAIResponsesFunctionCallOutputs(outputs, pendingCallIDs)
	return ordered, consumed, remainingPending
}

func orderOpenAIResponsesFunctionCallOutputs(outputs []ojson.Result, pendingCallIDs []string) ([]ojson.Result, []string) {
	ordered := make([]ojson.Result, 0, len(outputs))
	used := make([]bool, len(outputs))
	remainingPending := make([]string, 0, len(pendingCallIDs))
	for _, pendingID := range pendingCallIDs {
		match := -1
		for outputIndex, output := range outputs {
			if !used[outputIndex] && extractOpenAIResponsesCallID(output) == pendingID {
				match = outputIndex
				break
			}
		}
		if match < 0 {
			remainingPending = append(remainingPending, pendingID)
			continue
		}
		used[match] = true
		ordered = append(ordered, outputs[match])
	}
	for outputIndex, output := range outputs {
		if !used[outputIndex] {
			ordered = append(ordered, output)
		}
	}
	return ordered, remainingPending
}

func buildOpenAIResponsesFunctionCallModelContent(item ojson.Result, signature string, forwardMap map[string]string) []byte {
	modelContent := []byte(`{"role":"model","parts":[]}`)
	modelContent, _ = ojson.SetRawBytes(modelContent, "parts", translatorcommon.JoinRawArray([][]byte{buildOpenAIResponsesFunctionCallPart(item, signature, forwardMap)}))
	return modelContent
}

func buildOpenAIResponsesEmptyReasoningFunctionCallModelContent(item ojson.Result, signature, thoughtSignature string, forwardMap map[string]string) []byte {
	thoughtDoc := ojson.NewDocString(`{"text":"","thought":true,"thoughtSignature":""}`)
	_ = thoughtDoc.Set("thoughtSignature", thoughtSignature)
	parts := [][]byte{thoughtDoc.Bytes(), buildOpenAIResponsesFunctionCallPart(item, signature, forwardMap)}
	modelContent := []byte(`{"role":"model","parts":[]}`)
	modelContent, _ = ojson.SetRawBytes(modelContent, "parts", translatorcommon.JoinRawArray(parts))
	return modelContent
}

func buildOpenAIResponsesReasoningFunctionCallModelContent(thoughtText string, item ojson.Result, signature, thoughtSignature string, forwardMap map[string]string) []byte {
	parts := make([][]byte, 0, 2)
	if thoughtText != "" {
		thoughtDoc := ojson.NewDocString(`{"text":"","thought":true}`)
		_ = thoughtDoc.Set("text", thoughtText)
		if thoughtSignature != "" && thoughtSignature != geminiResponsesThoughtSignature {
			_ = thoughtDoc.Set("thoughtSignature", thoughtSignature)
		}
		parts = append(parts, thoughtDoc.Bytes())
	}
	parts = append(parts, buildOpenAIResponsesFunctionCallPart(item, signature, forwardMap))
	modelContent := []byte(`{"role":"model","parts":[]}`)
	modelContent, _ = ojson.SetRawBytes(modelContent, "parts", translatorcommon.JoinRawArray(parts))
	return modelContent
}

func buildOpenAIResponsesReasoningModelContent(thoughtText, visibleText, signature string, useGeminiNativeReasoningLayout bool) []byte {
	modelContent := []byte(`{"role":"model","parts":[]}`)
	hasRealSignature := signature != "" && signature != geminiResponsesThoughtSignature
	if useGeminiNativeReasoningLayout {
		if thoughtText == "" && visibleText == "" {
			if !hasRealSignature {
				return nil
			}
			carrier := []byte(`{"text":"","thoughtSignature":""}`)
			carrier, _ = ojson.SetBytes(carrier, "thoughtSignature", signature)
			return translatorcommon.SetRawArrayItems(modelContent, "parts", [][]byte{carrier})
		}
		var parts [][]byte
		if thoughtText != "" {
			thoughtDoc := ojson.NewDocString(`{"text":"","thought":true}`)
			_ = thoughtDoc.Set("text", thoughtText)
			if visibleText == "" && hasRealSignature {
				_ = thoughtDoc.Set("thoughtSignature", signature)
			}
			parts = append(parts, thoughtDoc.Bytes())
		}
		if visibleText != "" {
			visibleDoc := ojson.NewDocString(`{"text":""}`)
			_ = visibleDoc.Set("text", visibleText)
			if hasRealSignature {
				_ = visibleDoc.Set("thoughtSignature", signature)
			}
			parts = append(parts, visibleDoc.Bytes())
		}
		return translatorcommon.SetRawArrayItems(modelContent, "parts", parts)
	}

	thoughtDoc := ojson.NewDocString(`{"text":"","thought":true}`)
	_ = thoughtDoc.Set("text", thoughtText)
	if hasRealSignature {
		_ = thoughtDoc.Set("thoughtSignature", signature)
	}
	return translatorcommon.SetRawArrayItems(modelContent, "parts", [][]byte{thoughtDoc.Bytes()})
}

func openAIResponsesDetachedAfterOriginMatches(reasoningID, detachedID string) bool {
	detachedPrefix, _, hasMarker := strings.Cut(strings.TrimSpace(detachedID), "_detached_after_")
	if !hasMarker {
		return false
	}
	reasoningID = strings.TrimSpace(reasoningID)
	if !strings.HasPrefix(reasoningID, "rs_") || len(reasoningID) <= len("rs_") ||
		!strings.HasPrefix(detachedPrefix, "rs_") || len(detachedPrefix) <= len("rs_") {
		return true
	}
	if reasoningID == detachedPrefix {
		return true
	}
	if !strings.HasPrefix(reasoningID, detachedPrefix+"_") {
		return false
	}
	suffix := reasoningID[len(detachedPrefix)+1:]
	if suffix == "" {
		return false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return false
		}
	}
	return true
}

func openAIResponsesGeminiThoughtSignature(rawSignature string) string {
	if sig, ok := sigcompat.CompatibleSignatureForProviderBlock(sigcompat.SignatureProviderGemini, rawSignature, sigcompat.SignatureBlockKindGeminiModelPart); ok {
		return sig
	}
	return ""
}

func applyOpenAIResponsesTextFormatToGeminiDoc(outDoc *ojson.Doc, root ojson.Result) {
	textFormat := root.Get("text.format")
	if !textFormat.Exists() {
		return
	}

	formatType := strings.ToLower(strings.TrimSpace(textFormat.Get("type").String()))
	switch formatType {
	case "json_object":
		_ = outDoc.Set("generationConfig.responseMimeType", "application/json")
	case "json_schema":
		_ = outDoc.Set("generationConfig.responseMimeType", "application/json")

		schema := textFormat.Get("schema")
		if !schema.Exists() {
			schema = textFormat.Get("json_schema.schema")
		}
		if schema.Exists() {
			_ = outDoc.SetRaw("generationConfig.responseJsonSchema", schema.Raw)
		}
	}
}

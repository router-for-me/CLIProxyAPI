package responses

import (
	"fmt"
	"sort"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gemmux/cpa-translator/internal/cache"
	applypatch "github.com/gemmux/cpa-translator/internal/client/codex/apply-patch"
	"github.com/gemmux/cpa-translator/internal/signature"
	translatorcommon "github.com/gemmux/cpa-translator/internal/translator/common"
	"github.com/gemmux/cpa-translator/internal/util"
)

const syntheticResponsesIDPrefix = "resp_local_"

var syntheticResponsesUpstreamIDs = cache.NewBoundedLRU[string, string](1024, nil)

func isSyntheticResponsesID(id string) bool {
	return strings.HasPrefix(strings.TrimSpace(id), syntheticResponsesIDPrefix)
}

func recordSyntheticResponsesUpstreamID(localID, upstreamID string) {
	localID = strings.TrimSpace(localID)
	upstreamID = strings.TrimSpace(upstreamID)
	if !isSyntheticResponsesID(localID) || upstreamID == "" || isSyntheticResponsesID(upstreamID) {
		return
	}
	syntheticResponsesUpstreamIDs.Delete(localID)
	syntheticResponsesUpstreamIDs.GetOrAdd(localID, func() string { return strings.Clone(upstreamID) })
}

// ResolvePreviousResponseID resolves a client previous_response_id to a continuable
// upstream interaction ID. Synthetic local response IDs resolve only when the
// upstream provided a real interaction ID later in the same stream.
// UncontinuablePreviousResponseError is a request-scoped 400 error returned when
// a client tries to continue a conversation with a synthetic local response ID
// whose upstream interaction was never stored or has expired, without supplying
// the matching prior tool calls in input.
type UncontinuablePreviousResponseError struct {
	ID string
}

func (e *UncontinuablePreviousResponseError) Error() string {
	if e == nil || strings.TrimSpace(e.ID) == "" {
		return "previous_response_id cannot be continued without full input history"
	}
	return fmt.Sprintf("previous_response_id %q cannot be continued because the upstream interaction was not stored or has expired; resend full input history without previous_response_id", e.ID)
}

func (e *UncontinuablePreviousResponseError) StatusCode() int { return 400 }

func (e *UncontinuablePreviousResponseError) IsRequestScoped() bool { return true }

func ResolvePreviousResponseID(id string) (string, bool) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return "", false
	}
	if extID, ok := resolveExternalPreviousResponseID(trimmed); ok && extID != "" {
		return extID, true
	}
	if !isSyntheticResponsesID(trimmed) {
		return trimmed, true
	}
	return syntheticResponsesUpstreamIDs.Get(trimmed)
}

func interactionsInputHasUnmatchedToolResult(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	inputNode := doc.Get("input")
	if !inputNode.IsArray() {
		return false
	}
	callIDs := make(map[string]bool)
	unmatched := false
	inputNode.ForEach(func(_, step ojson.Result) bool {
		switch step.Get("type").String() {
		case "function_call":
			if id := firstNonEmpty(step.Get("call_id").String(), step.Get("id").String()); id != "" {
				callIDs[id] = true
			}
		case "function_result":
			callID := firstNonEmpty(step.Get("call_id").String(), step.Get("id").String())
			if callID == "" || !callIDs[callID] {
				unmatched = true
				return false
			}
		}
		return true
	})
	return unmatched
}

func ConvertOpenAIResponsesRequestToInteractions(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	return convertOpenAIResponsesRequestToInteractions(modelName, inputRawJSON, stream, false)
}

// convertOpenAIResponsesRequestToInteractions also reports a file, audio or video
// part Interactions cannot receive when it leaves a user turn with nothing to send.
func convertOpenAIResponsesRequestToInteractions(modelName string, inputRawJSON []byte, stream, replayDevin bool) ([]byte, error) {
	var drops translatorcommon.UserTurnDrops
	root := util.ParseGJSONBytesNoCopy(inputRawJSON)
	outDoc := ojson.NewDocString(`{"model":"","input":[]}`)
	model := requestModel(modelName, root)
	_ = outDoc.Set("model", model)
	if streamValue, ok := requestStreamValue(root, stream); ok {
		_ = outDoc.Set("stream", streamValue)
	}
	input := root.Get("input")
	leadingSystemTexts, preservedLeadingSteps, skipLeadingInput := extractLeadingResponsesSystemInstructions(input)
	instructions := root.Get("instructions")
	if instructions.Exists() || len(leadingSystemTexts) > 0 {
		var systemParts []string
		baseInstructions := ""
		if instructions.Exists() {
			baseInstructions = responsesInstructionsText(instructions)
			if strings.TrimSpace(baseInstructions) != "" {
				systemParts = append(systemParts, baseInstructions)
			}
		}
		systemParts = append(systemParts, leadingSystemTexts...)
		if len(systemParts) > 0 {
			_ = outDoc.Set("system_instruction", strings.Join(systemParts, "\n\n"))
		} else if instructions.Exists() {
			_ = outDoc.Set("system_instruction", baseInstructions)
		}
	}
	unresolvedSyntheticPrevID := ""
	if previousResponseID := firstNonEmpty(root.Get("previous_response_id").String(), root.Get("previous_interaction_id").String()); previousResponseID != "" {
		if resolvedID, ok := ResolvePreviousResponseID(previousResponseID); ok {
			_ = outDoc.Set("previous_interaction_id", resolvedID)
		} else if isSyntheticResponsesID(previousResponseID) {
			unresolvedSyntheticPrevID = previousResponseID
		}
	}
	if environmentID := firstNonEmpty(root.Get("environment_id").String(), root.Get("environment.id").String()); environmentID != "" {
		_ = outDoc.Set("environment_id", environmentID)
	}
	if agentConfig := root.Get("agent_config"); agentConfig.Exists() {
		_ = outDoc.SetRaw("agent_config", agentConfig.Raw)
	}
	forAntigravity := isAntigravityModel(model)
	devinModel := isDevinModel(model)
	forDevin := devinModel || replayDevin
	if input.Exists() {
		setResponsesInputOnInteractionsDoc(outDoc, input, skipLeadingInput, preservedLeadingSteps, forAntigravity, replayDevin, devinModel, &drops)
	}
	winners := appendResponsesToolsToInteractionsDoc(outDoc, root, forAntigravity, forDevin)
	if toolChoice := root.Get("tool_choice"); toolChoice.Exists() {
		hasDeclaredTools := len(winners) > 0 || (root.Get("tools").IsArray() && len(root.Get("tools").Array()) > 0)
		if parsed, ok := translatorcommon.ParseOpenAIToolChoiceToInteractionsWithOutcome(toolChoice, func(toolType, ns, name string) (string, translatorcommon.ToolChoiceTransformOutcome) {
			// appendResponsesToolsToInteractionsDoc only declares function/custom tools;
			// reject hosted-tool selectors rather than emitting undeclared tool references.
			if toolType != "" && toolType != "function" && toolType != "custom" && toolType != "tool" {
				return "", translatorcommon.ToolChoiceReject
			}
			localName := name
			qualified := name
			if ns != "" && name != "" {
				qualified = util.QualifyResponsesNamespaceToolName(ns, name)
			}
			if forDevin && (translatorcommon.IsDevinCodexAppAutomationUpdate(ns, localName) || translatorcommon.IsDevinCodexAppAutomationUpdate("", qualified)) {
				return "", translatorcommon.ToolChoiceOmit
			}
			if hasDeclaredTools {
				winner, exists := winners[qualified]
				if !exists {
					return "", translatorcommon.ToolChoiceReject
				}
				if (ns != "" || toolType == "function" || toolType == "custom") && (winner.Namespace != ns || winner.LocalName != localName) {
					return "", translatorcommon.ToolChoiceReject
				}
				if (toolType == "function" || toolType == "custom") && winner.ToolType != "" && !strings.EqualFold(winner.ToolType, toolType) {
					return "", translatorcommon.ToolChoiceReject
				}
			}
			mapped := qualified
			if forAntigravity && mapped != "" {
				mapped = translatorcommon.AntigravityToolNameToUpstream(mapped)
			}
			if mapped == "" {
				return "", translatorcommon.ToolChoiceReject
			}
			return mapped, translatorcommon.ToolChoiceKeep
		}); ok {
			translatorcommon.SetInteractionsToolChoiceDoc(outDoc, "generation_config.tool_choice", parsed)
		}
	}
	if effort := root.Get("reasoning.effort"); effort.Exists() && effort.Type == ojson.String {
		_ = outDoc.Set("generation_config.thinking_level", strings.ToLower(strings.TrimSpace(effort.String())))
	}
	if summary := root.Get("reasoning.summary"); summary.Exists() && summary.Type == ojson.String {
		_ = outDoc.Set("generation_config.thinking_summaries", summary.String())
	}
	if format := root.Get("response_format"); format.Exists() {
		_ = outDoc.SetRaw("response_format", format.Raw)
	} else if format := root.Get("text.format"); format.Exists() {
		_ = outDoc.SetRaw("response_format", format.Raw)
	}
	if isAntigravityModel(model) {
		if maxOutputTokens := firstExisting(root.Get("max_output_tokens"), root.Get("max_tokens"), root.Get("max_completion_tokens")); maxOutputTokens.Exists() && !root.Get("agent_config.max_total_tokens").Exists() {
			_ = outDoc.Set("agent_config.max_total_tokens", maxOutputTokens.Int())
		}
		for _, knob := range []string{"temperature", "top_p", "top_k", "stop_sequences", "max_output_tokens", "presence_penalty", "frequency_penalty", "candidate_count"} {
			_ = outDoc.Delete("generation_config." + knob)
		}
	} else {
		if maxOutputTokens := firstExisting(root.Get("max_output_tokens"), root.Get("max_tokens"), root.Get("max_completion_tokens")); maxOutputTokens.Exists() {
			_ = outDoc.Set("generation_config.max_output_tokens", maxOutputTokens.Int())
		}
		if temp := root.Get("temperature"); temp.Exists() {
			_ = outDoc.Set("generation_config.temperature", temp.Float())
		}
		if topP := root.Get("top_p"); topP.Exists() {
			_ = outDoc.Set("generation_config.top_p", topP.Float())
		}
		if presencePenalty := root.Get("presence_penalty"); presencePenalty.Exists() {
			_ = outDoc.Set("generation_config.presence_penalty", presencePenalty.Float())
		}
		if frequencyPenalty := root.Get("frequency_penalty"); frequencyPenalty.Exists() {
			_ = outDoc.Set("generation_config.frequency_penalty", frequencyPenalty.Float())
		}
		sequences := translatorcommon.OpenAIStopSequences(root.Get("stop"))
		if len(sequences) == 0 {
			sequences = translatorcommon.OpenAIStopSequences(root.Get("stop_sequences"))
		}
		if len(sequences) > 0 {
			_ = outDoc.Set("generation_config.stop_sequences", sequences)
		}
	}
	if errDrops := drops.Err(); errDrops != nil {
		return outDoc.Bytes(), errDrops
	}
	if unresolvedSyntheticPrevID != "" && interactionsInputHasUnmatchedToolResult(outDoc) {
		return nil, &UncontinuablePreviousResponseError{ID: unresolvedSyntheticPrevID}
	}
	return outDoc.Bytes(), nil
}

func ConvertInteractionsRequestToOpenAIResponses(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	root := util.ParseGJSONBytesNoCopy(inputRawJSON)
	outDoc := ojson.NewDocString(`{"model":"","input":[]}`)
	model := requestModel(modelName, root)
	_ = outDoc.Set("model", model)
	if stream || root.Get("stream").Bool() {
		_ = outDoc.Set("stream", true)
	}
	if instructions := interactionsSystemInstructionText(root); instructions != "" {
		_ = outDoc.Set("instructions", instructions)
	}
	if previousInteractionID := firstNonEmpty(root.Get("previous_interaction_id").String(), root.Get("previous_response_id").String()); previousInteractionID != "" {
		_ = outDoc.Set("previous_response_id", previousInteractionID)
	}
	if environmentID := firstNonEmpty(root.Get("environment_id").String(), root.Get("environment.id").String()); environmentID != "" {
		_ = outDoc.Set("environment_id", environmentID)
	}
	if agentConfig := root.Get("agent_config"); agentConfig.Exists() {
		_ = outDoc.SetRaw("agent_config", agentConfig.Raw)
	}
	forAntigravity := isAntigravityModel(model)
	if input := root.Get("input"); input.Exists() {
		setInteractionsInputOnResponsesDoc(outDoc, input, forAntigravity)
	}
	emittedTools := appendInteractionsToolsToResponsesDoc(outDoc, root.Get("tools"), forAntigravity)
	if parsed, ok := translatorcommon.ParseInteractionsToolChoice(translatorcommon.FindInteractionsToolChoice(root)); ok {
		if forAntigravity {
			parsed = parsed.MapAllowedTools(translatorcommon.AntigravityUpstreamToolNameToClient)
		}
		hasInputTools := root.Get("tools").IsArray() && len(root.Get("tools").Array()) > 0
		if parsed.HasWhitelist && hasInputTools {
			parsed = parsed.MapAllowedTools(func(name string) string {
				if _, ok := emittedTools[name]; ok {
					return name
				}
				return ""
			})
		}
		translatorcommon.SetOpenAIResponsesToolChoiceDoc(outDoc, parsed)
	}
	if effort := interactionsThinkingEffort(root); effort != "" {
		_ = outDoc.Set("reasoning.effort", effort)
	}
	if summary := root.Get("generation_config.thinking_summaries"); summary.Exists() && summary.Type == ojson.String {
		_ = outDoc.Set("reasoning.summary", summary.String())
	}
	if responseModalities := root.Get("response_modalities"); responseModalities.Exists() {
		_ = outDoc.SetRaw("modalities", responseModalities.Raw)
	}
	if serviceTier := root.Get("service_tier"); serviceTier.Exists() && serviceTier.Type == ojson.String {
		_ = outDoc.Set("service_tier", serviceTier.String())
	}
	if format := root.Get("response_format"); format.Exists() {
		_ = outDoc.SetRaw("text.format", format.Raw)
	}
	return outDoc.Bytes(), nil
}

func requestModel(modelName string, root ojson.Result) string {
	if strings.TrimSpace(modelName) != "" {
		return modelName
	}
	return root.Get("model").String()
}

func requestStreamValue(root ojson.Result, stream bool) (bool, bool) {
	if value := root.Get("stream"); value.Exists() {
		return value.Bool(), true
	}
	if stream {
		return true, true
	}
	return false, false
}

func responsesInstructionsText(instructions ojson.Result) string {
	if instructions.Type == ojson.String {
		return instructions.String()
	}
	if text := instructions.Get("text"); text.Exists() {
		return text.String()
	}
	if parts := instructions.Get("content"); parts.Exists() && parts.IsArray() {
		var builder strings.Builder
		parts.ForEach(func(_, part ojson.Result) bool {
			if text := part.Get("text").String(); text != "" {
				builder.WriteString(text)
			}
			return true
		})
		return builder.String()
	}
	return instructions.String()
}

func interactionsSystemInstructionText(root ojson.Result) string {
	sys := root.Get("system_instruction")
	if !sys.Exists() {
		return ""
	}
	if sys.Type == ojson.String {
		return sys.String()
	}
	if text := sys.Get("text"); text.Exists() {
		return text.String()
	}
	if parts := sys.Get("parts"); parts.Exists() && parts.IsArray() {
		var builder strings.Builder
		parts.ForEach(func(_, part ojson.Result) bool {
			if text := part.Get("text").String(); text != "" {
				builder.WriteString(text)
			}
			return true
		})
		return builder.String()
	}
	return ""
}

func interactionsThinkingEffort(root ojson.Result) string {
	for _, path := range []string{
		"generation_config.thinking_level",
		"generation_config.thinkingConfig.thinkingLevel",
		"generation_config.thinkingConfig.thinking_level",
		"generation_config.thinking_config.thinking_level",
	} {
		if level := root.Get(path); level.Exists() && level.Type == ojson.String {
			return strings.ToLower(strings.TrimSpace(level.String()))
		}
	}
	return ""
}

func isResponsesSystemMessageItem(item ojson.Result) bool {
	if !item.IsObject() {
		return false
	}
	itemType := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
	if itemType != "" && itemType != "message" {
		return false
	}
	role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
	return role == "system" || role == "developer"
}

// splitResponsesSystemContent extracts text parts to hoist into system_instruction
// and preserves any forwardable non-text parts (such as images, inline documents, or audio)
// so leading system/developer items never silently drop media attachments.
func splitResponsesSystemContent(content ojson.Result) (string, [][]byte) {
	if !content.Exists() {
		return "", nil
	}
	if content.Type == ojson.String {
		return content.String(), nil
	}
	var texts []string
	var nonTextParts [][]byte
	inspectPart := func(part ojson.Result) {
		if part.Type == ojson.String {
			if text := part.String(); text != "" {
				texts = append(texts, text)
			}
			return
		}
		if !part.IsObject() {
			return
		}
		partType := strings.ToLower(strings.TrimSpace(part.Get("type").String()))
		if partType == "" || partType == "input_text" || partType == "output_text" || partType == "text" {
			if text := part.Get("text"); text.Exists() && text.Type == ojson.String {
				if text.String() != "" {
					texts = append(texts, text.String())
				}
				return
			}
		}
		if converted, ok := responsesContentPartToInteractions(part); ok {
			if ojson.GetBytesNoCopy(converted, "type").String() == "text" {
				if text := ojson.GetBytesNoCopy(converted, "text").String(); text != "" {
					texts = append(texts, text)
				}
				return
			}
			nonTextParts = append(nonTextParts, converted)
		}
	}
	if content.IsObject() {
		inspectPart(content)
	} else if content.IsArray() {
		content.ForEach(func(_, part ojson.Result) bool {
			inspectPart(part)
			return true
		})
	}
	return strings.Join(texts, "\n"), nonTextParts
}

func buildResponsesUserInputStep(contentItems [][]byte) []byte {
	stepDoc := ojson.NewDocString(`{"type":"user_input","content":[]}`)
	translatorcommon.SetRawArrayItemsDoc(stepDoc, "content", contentItems)
	return stepDoc.Bytes()
}

func extractLeadingResponsesSystemInstructions(input ojson.Result) ([]string, [][]byte, int) {
	if !input.Exists() {
		return nil, nil, 0
	}
	if input.IsObject() {
		if !isResponsesSystemMessageItem(input) {
			return nil, nil, 0
		}
		text, nonTextParts := splitResponsesSystemContent(input.Get("content"))
		var texts []string
		if strings.TrimSpace(text) != "" {
			texts = append(texts, text)
		}
		var preservedSteps [][]byte
		if len(nonTextParts) > 0 {
			preservedSteps = append(preservedSteps, buildResponsesUserInputStep(nonTextParts))
		}
		return texts, preservedSteps, 1
	}
	if !input.IsArray() {
		return nil, nil, 0
	}
	var texts []string
	var preservedSteps [][]byte
	consumed := 0
	input.ForEach(func(_, item ojson.Result) bool {
		if !isResponsesSystemMessageItem(item) {
			return false
		}
		consumed++
		text, nonTextParts := splitResponsesSystemContent(item.Get("content"))
		if strings.TrimSpace(text) != "" {
			texts = append(texts, text)
		}
		if len(nonTextParts) > 0 {
			preservedSteps = append(preservedSteps, buildResponsesUserInputStep(nonTextParts))
		}
		return true
	})
	return texts, preservedSteps, consumed
}

func setResponsesInputOnInteractionsDoc(outDoc *ojson.Doc, input ojson.Result, skipLeading int, preservedLeadingSteps [][]byte, forAntigravity, replayDevin, devinModel bool, drops *translatorcommon.UserTurnDrops) {
	functionNamesByCallID := make(map[string]string)
	items := make([][]byte, 0, len(preservedLeadingSteps))
	items = append(items, preservedLeadingSteps...)
	if input.Type == ojson.String {
		items = append(items, interactionsTextStep("user_input", input.String()))
	} else if input.IsArray() {
		idx := 0
		input.ForEach(func(_, item ojson.Result) bool {
			if idx < skipLeading {
				idx++
				return true
			}
			idx++
			if converted := responsesInputItemToInteractions(item, functionNamesByCallID, forAntigravity, replayDevin, devinModel, drops); converted != nil {
				items = append(items, converted)
			}
			return true
		})
	} else if input.IsObject() {
		if skipLeading == 0 {
			if converted := responsesInputItemToInteractions(input, functionNamesByCallID, forAntigravity, replayDevin, devinModel, drops); converted != nil {
				items = append(items, converted)
			}
		}
	}
	if len(items) > 0 {
		_ = outDoc.SetRawBytes("input", translatorcommon.JoinRawArray(items))
	}
}

// responsesUserTurnDrops returns drops when the item is a real user turn. A
// mid-conversation system or developer message is sent as a user_input step,
// but it is not the user's own turn and must never be refused or hide an emptied one.
func responsesUserTurnDrops(role string, drops *translatorcommon.UserTurnDrops) *translatorcommon.UserTurnDrops {
	role = strings.ToLower(strings.TrimSpace(role))
	if role == "" || role == "user" {
		return drops
	}
	return nil
}

func responsesInputItemToInteractions(item ojson.Result, functionNamesByCallID map[string]string, forAntigravity, replayDevin, devinModel bool, drops *translatorcommon.UserTurnDrops) []byte {
	if item.Type == ojson.String {
		return interactionsTextStep("user_input", item.String())
	}
	itemType := strings.ToLower(strings.TrimSpace(item.Get("type").String()))
	role := strings.ToLower(strings.TrimSpace(item.Get("role").String()))
	if itemType == "" && role != "" {
		itemType = "message"
	}
	switch itemType {
	case "message":
		stepType := "user_input"
		turnDrops := responsesUserTurnDrops(role, drops)
		if role == "assistant" || role == "model" {
			stepType = "model_output"
			turnDrops = nil
		}
		content := item.Get("content")
		if stepType == "model_output" && content.Type == ojson.String && content.String() == "" {
			return nil
		}
		stepDoc := ojson.NewDocString(`{"type":"","content":[]}`)
		_ = stepDoc.Set("type", stepType)
		sendable := appendResponsesContentToInteractionsDoc(stepDoc, content, turnDrops)
		if stepType == "model_output" && sendable == 0 {
			return nil
		}
		return stepDoc.Bytes()
	case "function_call":
		callID := firstNonEmpty(item.Get("call_id").String(), item.Get("id").String())
		name := item.Get("name").String()
		if ns := item.Get("namespace").String(); ns != "" && name != "" {
			name = util.QualifyResponsesNamespaceToolName(ns, name)
		}
		if callID != "" && name != "" {
			functionNamesByCallID[callID] = name
		}
		return responsesFunctionCallToInteractions(item, forAntigravity)
	case "custom_tool_call":
		callID := firstNonEmpty(item.Get("call_id").String(), item.Get("id").String())
		name := item.Get("name").String()
		if ns := item.Get("namespace").String(); ns != "" && name != "" {
			name = util.QualifyResponsesNamespaceToolName(ns, name)
		}
		if callID != "" && name != "" {
			functionNamesByCallID[callID] = name
		}
		return responsesCustomToolCallToInteractions(item, forAntigravity)
	case "function_call_output", "custom_tool_call_output":
		return responsesFunctionOutputToInteractions(item, functionNamesByCallID, forAntigravity)
	case "reasoning":
		return responsesReasoningToInteractions(item, replayDevin, devinModel)
	case "input_text", "output_text", "text":
		stepType := "user_input"
		if itemType == "output_text" {
			stepType = "model_output"
			if item.Get("text").String() == "" {
				return nil
			}
		}
		return interactionsTextStep(stepType, item.Get("text").String())
	case "input_image", "output_image", "input_file", "input_audio", "input_video":
		stepType := "user_input"
		var turnDrops *translatorcommon.UserTurnDrops
		if itemType == "output_image" {
			stepType = "model_output"
		} else {
			turnDrops = drops
		}
		stepDoc := ojson.NewDocString(`{"type":"","content":[]}`)
		_ = stepDoc.Set("type", stepType)
		appendResponsesContentToInteractionsDoc(stepDoc, item, turnDrops)
		return stepDoc.Bytes()
	default:
		if content := item.Get("content"); content.Exists() {
			stepDoc := ojson.NewDocString(`{"type":"user_input","content":[]}`)
			appendResponsesContentToInteractionsDoc(stepDoc, content, responsesUserTurnDrops(role, drops))
			return stepDoc.Bytes()
		}
	}
	return nil
}

// appendResponsesContentToInteractionsDoc converts one message content into step
// content. A non-nil drops closes the user turn: an attachment that cannot be
// sent is recorded, and text or any other sendable part beside it keeps the turn
// alive. An empty text part is forwarded but does not count as sendable.
func appendResponsesContentToInteractionsDoc(stepDoc *ojson.Doc, content ojson.Result, drops *translatorcommon.UserTurnDrops) int {
	var contentItems [][]byte
	sendable := 0
	appendPart := func(item ojson.Result) {
		part, ok := responsesContentPartToInteractions(item)
		if !ok {
			if partType := item.Get("type").String(); drops != nil && isResponsesUnsendableAttachmentType(partType) {
				drops.Drop(partType)
			}
			return
		}
		contentItems = append(contentItems, part)
		if ojson.GetBytesNoCopy(part, "type").String() != "text" || ojson.GetBytesNoCopy(part, "text").String() != "" {
			sendable++
		}
	}
	if content.Type == ojson.String {
		part := []byte(`{"type":"text","text":""}`)
		part, _ = ojson.SetBytes(part, "text", content.String())
		contentItems = append(contentItems, part)
		if content.String() != "" {
			sendable++
		}
	} else if content.IsArray() {
		content.ForEach(func(_, item ojson.Result) bool {
			appendPart(item)
			return true
		})
	} else if content.IsObject() {
		appendPart(content)
	}
	if drops != nil {
		drops.EndTurn(sendable)
	}
	if len(contentItems) > 0 {
		translatorcommon.SetRawArrayItemsDoc(stepDoc, "content", contentItems)
	}
	return sendable
}

// isResponsesUnsendableAttachmentType reports the Responses attachment types
// whose loss must be refused when they leave a user turn empty. A file id,
// a part without bytes and a video have no Interactions counterpart.
func isResponsesUnsendableAttachmentType(partType string) bool {
	switch partType {
	case "input_file", "input_audio", "input_video":
		return true
	}
	return false
}

func responsesContentPartToInteractions(part ojson.Result) ([]byte, bool) {
	switch part.Get("type").String() {
	case "input_text", "output_text", "text":
		out := []byte(`{"type":"text","text":""}`)
		out, _ = ojson.SetBytes(out, "text", part.Get("text").String())
		return out, true
	case "input_image", "output_image":
		return responsesImagePartToInteractions(part), true
	case "input_file":
		return responsesFilePartToInteractions(part)
	case "input_audio":
		return responsesAudioPartToInteractions(part)
	}
	if text := part.Get("text"); text.Exists() {
		out := []byte(`{"type":"text","text":""}`)
		out, _ = ojson.SetBytes(out, "text", text.String())
		return out, true
	}
	return nil, false
}

// responsesFilePartToInteractions maps an input_file onto an Interactions
// document. Interactions takes inline bytes or a url; a bare file_id names a file
// only the OpenAI side can resolve, so it reports false.
func responsesFilePartToInteractions(part ojson.Result) ([]byte, bool) {
	filename := part.Get("filename").String()
	fallbackMIMEType := firstNonEmpty(part.Get("mime_type").String(), part.Get("mimeType").String())
	outDoc := ojson.NewDocString(`{"type":"document"}`)
	if filename != "" {
		_ = outDoc.Set("filename", filename)
	}
	hasContent := false
	if mimeType, data, ok := translatorcommon.NormalizeOpenAIFileData(filename, fallbackMIMEType, part.Get("file_data").String()); ok {
		_ = outDoc.Set("mime_type", mimeType)
		_ = outDoc.Set("data", data)
		hasContent = true
	}
	if fileURL := part.Get("file_url").String(); fileURL != "" {
		_ = outDoc.Set("file_url", fileURL)
		hasContent = true
	}
	return outDoc.Bytes(), hasContent
}

// responsesAudioPartToInteractions maps an input_audio with inline bytes onto an
// Interactions audio part.
func responsesAudioPartToInteractions(part ojson.Result) ([]byte, bool) {
	audio := part.Get("input_audio")
	data := firstNonEmpty(audio.Get("data").String(), part.Get("data").String())
	if data == "" {
		return nil, false
	}
	outDoc := ojson.NewDocString(`{"type":"audio","data":""}`)
	_ = outDoc.Set("data", data)
	if format := firstNonEmpty(audio.Get("format").String(), part.Get("format").String()); format != "" {
		setInteractionsAudioFormatDoc(outDoc, responsesInputAudioMIMEType(format))
	}
	return outDoc.Bytes(), true
}

func setInteractionsAudioFormatDoc(outDoc *ojson.Doc, mimeType string) {
	normalized, isRawPCM := normalizeInteractionsAudioMIMEType(mimeType)
	if normalized != "" {
		_ = outDoc.Set("mime_type", normalized)
	}
	if isRawPCM {
		_ = outDoc.Set("channels", 1)
	}
}

func responsesInputAudioMIMEType(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "wav":
		return "audio/wav"
	case "flac":
		return "audio/flac"
	case "opus":
		return "audio/opus"
	case "ogg":
		return "audio/ogg"
	case "aac":
		return "audio/aac"
	case "aiff":
		return "audio/aiff"
	case "webm":
		return "audio/webm"
	case "m4a", "mp4":
		return "audio/m4a"
	case "pcm16", "pcm":
		return "audio/pcm"
	case "l16":
		return "audio/l16"
	case "mp3", "mpeg":
		return "audio/mpeg"
	default:
		return "audio/mpeg"
	}
}

func responsesImagePartToInteractions(part ojson.Result) []byte {
	outDoc := ojson.NewDocString(`{"type":"image"}`)
	imageURL := firstNonEmpty(part.Get("image_url").String(), part.Get("url").String())
	if mimeType, data, ok := parseDataURL(imageURL); ok {
		_ = outDoc.Set("mime_type", mimeType)
		_ = outDoc.Set("data", data)
		return outDoc.Bytes()
	}
	if data := part.Get("data").String(); data != "" {
		_ = outDoc.Set("data", data)
		if mimeType := part.Get("mime_type").String(); mimeType != "" {
			_ = outDoc.Set("mime_type", mimeType)
		}
		return outDoc.Bytes()
	}
	if imageURL != "" {
		_ = outDoc.Set("image_url", imageURL)
	}
	return outDoc.Bytes()
}

func responsesFunctionCallToInteractions(item ojson.Result, forAntigravity bool) []byte {
	outDoc := ojson.NewDocString(`{"type":"function_call","name":"","arguments":{}}`)
	name := item.Get("name").String()
	if ns := item.Get("namespace").String(); ns != "" && name != "" {
		name = util.QualifyResponsesNamespaceToolName(ns, name)
	}
	if forAntigravity {
		name = translatorcommon.AntigravityToolNameToUpstream(name)
	}
	_ = outDoc.Set("name", name)
	if callID := firstNonEmpty(item.Get("call_id").String(), item.Get("id").String()); callID != "" {
		_ = outDoc.Set("call_id", callID)
	}
	setJSONValueDoc(outDoc, "arguments", item.Get("arguments"), `{}`)
	return outDoc.Bytes()
}

func responsesCustomToolCallToInteractions(item ojson.Result, forAntigravity bool) []byte {
	outDoc := ojson.NewDocString(`{"type":"function_call","name":"","arguments":{}}`)
	name := item.Get("name").String()
	if ns := item.Get("namespace").String(); ns != "" && name != "" {
		name = util.QualifyResponsesNamespaceToolName(ns, name)
	}
	if forAntigravity {
		name = translatorcommon.AntigravityToolNameToUpstream(name)
	}
	_ = outDoc.Set("name", name)
	if callID := firstNonEmpty(item.Get("call_id").String(), item.Get("id").String()); callID != "" {
		_ = outDoc.Set("call_id", callID)
	}
	if input := item.Get("input"); input.Exists() {
		_ = outDoc.Set("arguments.input", input.String())
	} else {
		setJSONValueDoc(outDoc, "arguments", item.Get("arguments"), `{}`)
	}
	return outDoc.Bytes()
}

func responsesFunctionOutputToInteractions(item ojson.Result, functionNamesByCallID map[string]string, forAntigravity bool) []byte {
	outDoc := ojson.NewDocString(`{"type":"function_result","name":"","result":{}}`)
	callID := firstNonEmpty(item.Get("call_id").String(), item.Get("id").String())
	name := item.Get("name").String()
	if ns := item.Get("namespace").String(); ns != "" && name != "" {
		name = util.QualifyResponsesNamespaceToolName(ns, name)
	}
	if name == "" && callID != "" {
		name = functionNamesByCallID[callID]
	}
	if name != "" {
		if forAntigravity {
			name = translatorcommon.AntigravityToolNameToUpstream(name)
		}
		_ = outDoc.Set("name", name)
	}
	if callID != "" {
		_ = outDoc.Set("call_id", callID)
	}
	result := item.Get("output")
	if !result.Exists() {
		result = item.Get("result")
	}
	if result.IsArray() && responsesToolOutputHasContentParts(result) {
		translatorcommon.SetRawArrayItemsDoc(outDoc, "result", responsesToolOutputArrayToInteractions(result))
		return outDoc.Bytes()
	}
	setJSONValueDoc(outDoc, "result", result, `{}`)
	return outDoc.Bytes()
}

func responsesToolOutputHasContentParts(arr ojson.Result) bool {
	found := false
	arr.ForEach(func(_, part ojson.Result) bool {
		if !part.IsObject() {
			return true
		}
		switch part.Get("type").String() {
		case "input_text", "output_text", "input_image", "input_file", "input_audio":
			found = true
			return false
		}
		return true
	})
	return found
}

func responsesToolOutputTextBlock(text string) []byte {
	doc := ojson.NewDocString(`{"type":"text","text":""}`)
	_ = doc.Set("text", text)
	return doc.Bytes()
}

func responsesToolOutputStringField(value ojson.Result) string {
	if value.Type != ojson.String {
		return ""
	}
	return strings.TrimSpace(value.String())
}

// responsesToolOutputUnconvertibleFallback produces a compact placeholder
// without serializing raw Base64 media payloads as plain text.
func responsesToolOutputUnconvertibleFallback(partType string, part ojson.Result) []byte {
	if fileID := responsesToolOutputStringField(part.Get("file_id")); fileID != "" {
		return responsesToolOutputTextBlock(fmt.Sprintf("[%s: file_id=%s]", partType, fileID))
	}
	return responsesToolOutputTextBlock(fmt.Sprintf("[unconvertible %s]", partType))
}

func responsesToolOutputImagePartToInteractions(part ojson.Result) ([]byte, bool) {
	imageURL := responsesToolOutputStringField(part.Get("image_url"))
	if imageURL == "" {
		return nil, false
	}
	outDoc := ojson.NewDocString(`{"type":"image"}`)
	if mimeType, data, ok := parseDataURL(imageURL); ok {
		if data == "" {
			return nil, false
		}
		_ = outDoc.Set("mime_type", mimeType)
		_ = outDoc.Set("data", data)
		return outDoc.Bytes(), true
	}
	_ = outDoc.Set("uri", imageURL)
	return outDoc.Bytes(), true
}

func responsesToolOutputFilePartToInteractions(part ojson.Result) ([]byte, bool) {
	filename := responsesToolOutputStringField(part.Get("filename"))
	outDoc := ojson.NewDocString(`{"type":"document"}`)
	if fileData := responsesToolOutputStringField(part.Get("file_data")); fileData != "" {
		if mimeType, data, ok := translatorcommon.NormalizeOpenAIFileData(filename, "", fileData); ok && data != "" {
			_ = outDoc.Set("mime_type", mimeType)
			_ = outDoc.Set("data", data)
			return outDoc.Bytes(), true
		}
		return nil, false
	}
	if fileURL := responsesToolOutputStringField(part.Get("file_url")); fileURL != "" {
		_ = outDoc.Set("uri", fileURL)
		return outDoc.Bytes(), true
	}
	return nil, false
}

func normalizeInteractionsAudioMIMEType(mimeType string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "audio/pcm":
		return "audio/l16", true
	case "audio/mp4":
		return "audio/m4a", false
	default:
		return strings.ToLower(strings.TrimSpace(mimeType)), false
	}
}

func responsesToolOutputAudioPartToInteractions(part ojson.Result) ([]byte, bool) {
	// Official OpenAI Responses ResponseInputAudioURLParam: audio_url (base64 data URL) + optional format object.
	if audioURL := responsesToolOutputStringField(part.Get("audio_url")); audioURL != "" {
		mimeType, data, ok := parseDataURL(audioURL)
		if !ok || data == "" {
			return nil, false
		}
		sampleRate := int64(0)
		if fmtObj := part.Get("format"); fmtObj.IsObject() {
			if fmtType := responsesToolOutputStringField(fmtObj.Get("type")); fmtType != "" {
				mimeType = fmtType
			}
			if sr := fmtObj.Get("sample_rate"); sr.Exists() && sr.Int() > 0 {
				sampleRate = sr.Int()
			}
		}
		outDoc := ojson.NewDocString(`{"type":"audio"}`)
		setInteractionsAudioFormatDoc(outDoc, mimeType)
		if sampleRate > 0 {
			_ = outDoc.Set("sample_rate", sampleRate)
		}
		_ = outDoc.Set("data", data)
		return outDoc.Bytes(), true
	}
	// Official OpenAI Responses ResponseInputAudioParam: input_audio.{data, format}.
	if audio := part.Get("input_audio"); audio.IsObject() {
		data := responsesToolOutputStringField(audio.Get("data"))
		if data == "" {
			return nil, false
		}
		outDoc := ojson.NewDocString(`{"type":"audio"}`)
		if format := responsesToolOutputStringField(audio.Get("format")); format != "" {
			setInteractionsAudioFormatDoc(outDoc, responsesInputAudioMIMEType(format))
		}
		_ = outDoc.Set("data", data)
		return outDoc.Bytes(), true
	}
	return nil, false
}

func isValidInteractionsContentPart(part ojson.Result) bool {
	switch part.Get("type").String() {
	case "text":
		return part.Get("text").Type == ojson.String
	case "image", "document", "audio", "video":
		return responsesToolOutputStringField(part.Get("data")) != "" || responsesToolOutputStringField(part.Get("uri")) != ""
	default:
		return false
	}
}

func responsesToolOutputArrayToInteractions(arr ojson.Result) [][]byte {
	items := make([][]byte, 0, 4)
	arr.ForEach(func(_, part ojson.Result) bool {
		if part.Type == ojson.String {
			items = append(items, responsesToolOutputTextBlock(part.String()))
			return true
		}
		if !part.IsObject() {
			items = append(items, responsesToolOutputTextBlock(strings.TrimSpace(part.Raw)))
			return true
		}
		partType := part.Get("type").String()
		switch partType {
		case "input_text", "output_text":
			items = append(items, responsesToolOutputTextBlock(part.Get("text").String()))
		case "input_image":
			if converted, ok := responsesToolOutputImagePartToInteractions(part); ok {
				items = append(items, converted)
			} else {
				items = append(items, responsesToolOutputUnconvertibleFallback(partType, part))
			}
		case "input_file":
			if converted, ok := responsesToolOutputFilePartToInteractions(part); ok {
				items = append(items, converted)
			} else {
				items = append(items, responsesToolOutputUnconvertibleFallback(partType, part))
			}
		case "input_audio":
			if converted, ok := responsesToolOutputAudioPartToInteractions(part); ok {
				items = append(items, converted)
			} else {
				items = append(items, responsesToolOutputUnconvertibleFallback(partType, part))
			}
		default:
			if isValidInteractionsContentPart(part) {
				items = append(items, []byte(strings.TrimSpace(part.Raw)))
			} else {
				items = append(items, responsesToolOutputTextBlock(strings.TrimSpace(part.Raw)))
			}
		}
		return true
	})
	return items
}

// responsesReasoningToInteractions restores supported signatures on tool-call turns.
func responsesReasoningToInteractions(item ojson.Result, replayDevin, devinModel bool) []byte {
	content := item.Get("encrypted_content")
	if content.Type != ojson.String {
		return nil
	}
	raw := content.String()
	sig := strings.TrimSpace(raw)
	if sig == "" {
		return nil
	}
	var texts []string
	item.Get("summary").ForEach(func(_, part ojson.Result) bool {
		if t := part.Get("text").String(); t != "" {
			texts = append(texts, t)
		}
		return true
	})
	if replayDevin {
		openAI := signature.IsDevinOpenAIReasoningSignature(raw)
		// Devin issues Gemini thought signatures in the unprefixed Vertex bare-Tink envelope.
		// Replay only that shape: Devin rejects a request whose signature it cannot verify.
		gemini := !strings.Contains(sig, "#") && signature.IsGeminiVertexBareTinkSignature(sig)
		if !openAI && !gemini && !strings.HasPrefix(sig, "sealed.v1.") {
			return nil
		}
		stepDoc := ojson.NewDocString(`{"type":"thought","content":[{"type":"text","text":""}],"signature":""}`)
		_ = stepDoc.Set("content.0.text", strings.Join(texts, "\n\n"))
		if openAI {
			sig = raw
			_ = stepDoc.Set("signature_type", "openai")
		} else if gemini {
			_ = stepDoc.Set("signature_type", "gemini")
		}
		_ = stepDoc.Set("signature", sig)
		return stepDoc.Bytes()
	}
	if strings.HasPrefix(sig, "sealed.v1.") {
		stepDoc := ojson.NewDocString(`{"type":"thought","content":[{"type":"text","text":""}],"signature":""}`)
		_ = stepDoc.Set("content.0.text", strings.Join(texts, "\n\n"))
		_ = stepDoc.Set("signature", sig)
		return stepDoc.Bytes()
	}
	if devinModel || strings.Contains(sig, "#") {
		return nil
	}
	info, errInspect := signature.InspectGeminiThoughtSignature(sig, signature.GeminiThoughtSignatureValidationOptions{
		RequireKnownEnvelope: true,
	})
	if errInspect != nil || info == nil || info.IsBypassSentinel {
		return nil
	}
	// Only replay Google AI Studio / Google AI Ultra protobuf-field-2 Gemini thought
	// signatures outside the Devin route; bare Tink signatures belong to Devin/Vertex
	// and must not cross routes.
	if info.Envelope != signature.GeminiThoughtSignatureEnvelopeProtobufField2 {
		return nil
	}
	stepDoc := ojson.NewDocString(`{"type":"thought","signature":""}`)
	_ = stepDoc.Set("signature", sig)
	if len(texts) > 0 {
		summaryItems := make([][]byte, 0, len(texts))
		for _, text := range texts {
			partDoc := ojson.NewDocString(`{"type":"text","text":""}`)
			_ = partDoc.Set("text", text)
			summaryItems = append(summaryItems, partDoc.Bytes())
		}
		translatorcommon.SetRawArrayItemsDoc(stepDoc, "summary", summaryItems)
	}
	return stepDoc.Bytes()
}

func interactionsTextStep(stepType, text string) []byte {
	stepDoc := ojson.NewDocString(`{"type":"","content":[{"type":"text","text":""}]}`)
	_ = stepDoc.Set("type", stepType)
	_ = stepDoc.Set("content.0.text", text)
	return stepDoc.Bytes()
}

func appendResponsesToolsToInteractionsDoc(outDoc *ojson.Doc, root ojson.Result, forAntigravity bool, forDevin bool) map[string]util.ResponsesToolDescriptor {
	if !root.Exists() {
		return nil
	}
	targetRoot := root
	if root.IsArray() {
		targetRoot = ojson.Parse(`{"tools":` + root.Raw + `}`)
	}
	winners := util.CollectResponsesToolWinners(targetRoot)
	if len(winners) == 0 {
		return nil
	}
	ordered := make([]util.ResponsesToolDescriptor, 0, len(winners))
	for _, winner := range winners {
		ordered = append(ordered, winner)
	}
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].Order < ordered[j].Order
	})

	var toolItems [][]byte
	for _, descriptor := range ordered {
		if forDevin && (translatorcommon.IsDevinCodexAppAutomationUpdate(descriptor.Namespace, descriptor.LocalName) || translatorcommon.IsDevinCodexAppAutomationUpdate("", descriptor.Name)) {
			continue
		}

		name := descriptor.Name
		if forAntigravity {
			name = translatorcommon.AntigravityToolNameToUpstream(name)
		}

		itemDoc := ojson.NewDocString(`{"type":"function","name":""}`)
		_ = itemDoc.Set("name", name)
		desc := util.ResponsesToolDescription(descriptor.Tool)
		if applypatch.IsCustomTool(descriptor.Tool) {
			desc = applypatch.Description(descriptor.Tool)
		} else if descriptor.ToolType == "custom" {
			desc = util.ResponsesCustomToolDescription(descriptor.Tool)
		}
		if desc != "" {
			if forDevin {
				desc = translatorcommon.SanitizeDevinToolDescription(descriptor.Name, desc)
				if descriptor.LocalName != "" && descriptor.LocalName != descriptor.Name {
					desc = translatorcommon.SanitizeDevinToolDescription(descriptor.LocalName, desc)
				}
			}
			_ = itemDoc.Set("description", desc)
		}

		if applypatch.IsCustomTool(descriptor.Tool) {
			_ = itemDoc.SetRawBytes("parameters", applypatch.Parameters())
		} else if descriptor.ToolType == "custom" {
			_ = itemDoc.SetRaw("parameters", `{"type":"object","properties":{"input":{"type":"string"}},"required":["input"]}`)
		} else {
			params := util.ResponsesToolParameters(descriptor.Tool)
			if params.Exists() {
				_ = itemDoc.SetRaw("parameters", params.Raw)
				util.StripDanglingJSONSchemaRefsDoc(itemDoc, "parameters")
			}
		}

		toolItems = append(toolItems, itemDoc.Bytes())
	}

	if len(toolItems) > 0 {
		_ = outDoc.SetRawBytes("tools", translatorcommon.JoinRawArray(toolItems))
	}
	return winners
}

func setInteractionsInputOnResponsesDoc(outDoc *ojson.Doc, input ojson.Result, forAntigravity bool) {
	items := make([][]byte, 0)
	if input.Type == ojson.String {
		items = append(items, interactionsTextMessage(input.String()))
	} else if input.IsArray() {
		input.ForEach(func(_, item ojson.Result) bool {
			if converted := interactionsInputItemToResponses(item, forAntigravity); converted != nil {
				items = append(items, converted)
			}
			return true
		})
	} else if input.IsObject() {
		if converted := interactionsInputItemToResponses(input, forAntigravity); converted != nil {
			items = append(items, converted)
		}
	}
	if len(items) > 0 {
		_ = outDoc.SetRawBytes("input", translatorcommon.JoinRawArray(items))
	}
}

func interactionsTextMessage(text string) []byte {
	item := []byte(`{"type":"message","role":"user","content":[{"type":"input_text","text":""}]}`)
	item, _ = ojson.SetBytes(item, "content.0.text", text)
	return item
}

func interactionsInputItemToResponses(item ojson.Result, forAntigravity bool) []byte {
	switch item.Get("type").String() {
	case "user_input":
		return interactionsMessageToResponses(item, "user")
	case "model_output":
		return interactionsMessageToResponses(item, "assistant")
	case "thought":
		return interactionsThoughtToResponses(item)
	case "function_call":
		return interactionsFunctionCallToResponses(item, forAntigravity)
	case "function_result":
		return interactionsFunctionResultToResponses(item, forAntigravity)
	default:
		if item.Type == ojson.String {
			return interactionsTextMessage(item.String())
		}
	}
	return nil
}

func interactionsMessageToResponses(item ojson.Result, role string) []byte {
	var contentItems [][]byte
	content := item.Get("content")
	if content.Type == ojson.String {
		partType := "input_text"
		if role == "assistant" {
			partType = "output_text"
		}
		partDoc := ojson.NewDocString(`{"type":"","text":""}`)
		_ = partDoc.Set("type", partType)
		_ = partDoc.Set("text", content.String())
		contentItems = append(contentItems, partDoc.Bytes())
	} else {
		content.ForEach(func(_, part ojson.Result) bool {
			if converted, ok := interactionsContentPartToResponses(part, role); ok {
				contentItems = append(contentItems, converted)
			}
			return true
		})
	}
	outDoc := ojson.NewDocString(`{"type":"message","role":"","content":[]}`)
	_ = outDoc.Set("role", role)
	translatorcommon.SetRawArrayItemsDoc(outDoc, "content", contentItems)
	return outDoc.Bytes()
}

func interactionsThoughtToResponses(item ojson.Result) []byte {
	var summaryItems [][]byte
	for _, text := range interactionsContentTexts(item.Get("content")) {
		part := []byte(`{"type":"summary_text","text":""}`)
		part, _ = ojson.SetBytes(part, "text", text)
		summaryItems = append(summaryItems, part)
	}
	out := []byte(`{"type":"reasoning","summary":[]}`)
	out = translatorcommon.SetRawArrayItems(out, "summary", summaryItems)
	return out
}

func interactionsContentPartToResponses(part ojson.Result, role string) ([]byte, bool) {
	partType := part.Get("type").String()
	if partType == "" && part.Get("text").Exists() {
		partType = "text"
	}
	switch partType {
	case "text":
		outType := "input_text"
		if role == "assistant" {
			outType = "output_text"
		}
		outDoc := ojson.NewDocString(`{"type":"","text":""}`)
		_ = outDoc.Set("type", outType)
		_ = outDoc.Set("text", part.Get("text").String())
		return outDoc.Bytes(), true
	case "image":
		outType := "input_image"
		if role == "assistant" {
			outType = "output_image"
		}
		outDoc := ojson.NewDocString(`{"type":""}`)
		_ = outDoc.Set("type", outType)
		imageURL := interactionsMediaDataURL(part)
		if imageURL != "" {
			_ = outDoc.Set("image_url", imageURL)
		}
		return outDoc.Bytes(), true
	case "audio":
		out := []byte(`{"type":"output_text","text":""}`)
		format := mediaFormat(part.Get("mime_type").String())
		out, _ = ojson.SetBytes(out, "text", "Audio content: inline data (Format: "+format+")")
		return out, true
	case "video", "document":
		outType := "input_file"
		if role == "assistant" {
			outType = "output_file"
		}
		outDoc := ojson.NewDocString(`{"type":""}`)
		_ = outDoc.Set("type", outType)
		if dataURL := interactionsMediaDataURL(part); dataURL != "" {
			_ = outDoc.Set("file_data", dataURL)
		}
		if filename := part.Get("filename").String(); filename != "" {
			_ = outDoc.Set("filename", filename)
		}
		return outDoc.Bytes(), true
	}
	return nil, false
}

func interactionsFunctionCallToResponsesDocWithIdentity(item ojson.Result, forAntigravity bool, toolIdentityMap map[string]util.ResponsesToolIdentity) *ojson.Doc {
	rawName := item.Get("name").String()
	name := rawName
	var namespace string
	var isCustom bool
	if forAntigravity {
		name = translatorcommon.AntigravityUpstreamToolNameToClient(name)
	}
	if toolIdentityMap != nil {
		if identity, ok := toolIdentityMap[rawName]; ok {
			name = identity.Name
			namespace = identity.Namespace
			isCustom = identity.Custom
		} else if identity, ok := toolIdentityMap[name]; ok {
			name = identity.Name
			namespace = identity.Namespace
			isCustom = identity.Custom
		}
	}

	callID := firstNonEmpty(item.Get("call_id").String(), item.Get("id").String())
	if isCustom {
		outDoc := ojson.NewDocString(`{"type":"custom_tool_call","call_id":"","name":"","input":""}`)
		if callID != "" {
			_ = outDoc.Set("call_id", callID)
		}
		if namespace != "" {
			_ = outDoc.Set("namespace", namespace)
		}
		_ = outDoc.Set("name", name)
		inputStr := util.UnwrapResponsesCustomToolInput(jsonStringValue(item.Get("arguments"), "{}"))
		_ = outDoc.Set("input", inputStr)
		return outDoc
	}

	outDoc := ojson.NewDocString(`{"type":"function_call","call_id":"","name":"","arguments":"{}"}`)
	if callID != "" {
		_ = outDoc.Set("call_id", callID)
	}
	if namespace != "" {
		_ = outDoc.Set("namespace", namespace)
	}
	_ = outDoc.Set("name", name)
	_ = translatorcommon.SetStringWithoutHTMLEscapeDoc(outDoc, "arguments", jsonStringValue(item.Get("arguments"), "{}"))
	return outDoc
}

func interactionsFunctionCallToResponsesWithIdentity(item ojson.Result, forAntigravity bool, toolIdentityMap map[string]util.ResponsesToolIdentity) []byte {
	return interactionsFunctionCallToResponsesDocWithIdentity(item, forAntigravity, toolIdentityMap).Bytes()
}

func interactionsFunctionCallToResponses(item ojson.Result, forAntigravity bool) []byte {
	return interactionsFunctionCallToResponsesWithIdentity(item, forAntigravity, nil)
}

func interactionsFunctionResultToResponses(item ojson.Result, forAntigravity bool) []byte {
	outDoc := ojson.NewDocString(`{"type":"function_call_output","call_id":"","output":""}`)
	if callID := firstNonEmpty(item.Get("call_id").String(), item.Get("id").String()); callID != "" {
		_ = outDoc.Set("call_id", callID)
	}
	if name := item.Get("name").String(); name != "" {
		if forAntigravity {
			name = translatorcommon.AntigravityUpstreamToolNameToClient(name)
		}
		_ = outDoc.Set("name", name)
	}
	result := item.Get("result")
	if !result.Exists() {
		result = item.Get("output")
	}
	_ = outDoc.Set("output", jsonStringValue(result, ""))
	return outDoc.Bytes()
}

func appendInteractionsToolsToResponsesDoc(outDoc *ojson.Doc, tools ojson.Result, forAntigravity bool) map[string]struct{} {
	if !tools.Exists() || !tools.IsArray() {
		return nil
	}
	var toolItems [][]byte
	emitted := make(map[string]struct{})
	tools.ForEach(func(_, tool ojson.Result) bool {
		if converted, name, ok := responsesToolFromInteractionsTool(tool, forAntigravity); ok {
			toolItems = append(toolItems, converted)
			emitted[name] = struct{}{}
		}
		if decls := tool.Get("function_declarations"); decls.Exists() && decls.IsArray() {
			decls.ForEach(func(_, decl ojson.Result) bool {
				if converted, name, ok := responsesToolFromInteractionsTool(decl, forAntigravity); ok {
					toolItems = append(toolItems, converted)
					emitted[name] = struct{}{}
				}
				return true
			})
		}
		return true
	})
	if len(toolItems) > 0 {
		_ = outDoc.SetRawBytes("tools", translatorcommon.JoinRawArray(toolItems))
	}
	return emitted
}

func responsesToolFromInteractionsTool(tool ojson.Result, forAntigravity bool) ([]byte, string, bool) {
	name := firstNonEmpty(tool.Get("name").String(), tool.Get("function.name").String())
	if name == "" {
		return nil, "", false
	}
	if forAntigravity {
		name = translatorcommon.AntigravityUpstreamToolNameToClient(name)
	}
	outDoc := ojson.NewDocString(`{"type":"function","name":""}`)
	_ = outDoc.Set("name", name)
	copyOptionalStringDoc(outDoc, "description", firstExisting(tool.Get("description"), tool.Get("function.description")))
	copyOptionalRawDoc(outDoc, "parameters", firstExisting(tool.Get("parameters"), tool.Get("function.parameters"), tool.Get("parametersJsonSchema")))
	return outDoc.Bytes(), name, true
}

func interactionsContentTexts(content ojson.Result) []string {
	texts := make([]string, 0)
	if content.Type == ojson.String {
		return append(texts, content.String())
	}
	if content.IsArray() {
		content.ForEach(func(_, part ojson.Result) bool {
			if text := firstNonEmpty(part.Get("text").String(), part.Get("content.text").String()); text != "" {
				texts = append(texts, text)
			}
			return true
		})
	}
	return texts
}

func interactionsMediaDataURL(part ojson.Result) string {
	if url := firstNonEmpty(part.Get("image_url").String(), part.Get("file_data").String(), part.Get("url").String()); url != "" {
		return url
	}
	data := part.Get("data").String()
	if data == "" {
		return ""
	}
	mimeType := part.Get("mime_type").String()
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	return "data:" + mimeType + ";base64," + data
}

func mediaFormat(mimeType string) string {
	if mimeType == "" {
		return "unknown"
	}
	if _, format, ok := strings.Cut(mimeType, "/"); ok && format != "" {
		return format
	}
	return mimeType
}

func parseDataURL(value string) (string, string, bool) {
	if !strings.HasPrefix(value, "data:") {
		return "", "", false
	}
	header, data, ok := strings.Cut(strings.TrimPrefix(value, "data:"), ",")
	if !ok {
		return "", "", false
	}
	mimeType, _, _ := strings.Cut(header, ";")
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	return mimeType, data, true
}

func setJSONValueDoc(outDoc *ojson.Doc, path string, value ojson.Result, defaultRaw string) {
	if !value.Exists() {
		_ = outDoc.SetRaw(path, defaultRaw)
		return
	}
	if value.Type == ojson.String && ojson.Valid(value.String()) {
		_ = outDoc.SetRaw(path, value.String())
		return
	}
	if value.Type == ojson.String {
		_ = outDoc.Set(path, value.String())
		return
	}
	_ = outDoc.SetRaw(path, value.Raw)
}

func jsonStringValue(value ojson.Result, fallback string) string {
	if !value.Exists() {
		return fallback
	}
	if value.Type == ojson.String {
		return value.String()
	}
	return value.Raw
}

func copyOptionalStringDoc(outDoc *ojson.Doc, path string, value ojson.Result) {
	if value.Exists() {
		_ = outDoc.Set(path, value.String())
	}
}

func copyOptionalRawDoc(outDoc *ojson.Doc, path string, value ojson.Result) {
	if value.Exists() {
		_ = outDoc.SetRaw(path, value.Raw)
	}
}

func isAntigravityModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "antigravity")
}

func isDevinModel(model string) bool {
	clean := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(clean, "devin/") || clean == "devin" || strings.Contains(clean, "devin")
}

func firstExisting(values ...ojson.Result) ojson.Result {
	for _, value := range values {
		if value.Exists() {
			return value
		}
	}
	return ojson.Result{}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

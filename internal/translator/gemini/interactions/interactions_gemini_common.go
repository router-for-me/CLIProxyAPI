package interactions

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

type StreamState struct {
	Started          bool
	Finished         bool
	Completed        bool
	Done             bool
	ActiveStepOpen   bool
	PendingUsage     ojson.Result
	HasPendingUsage  bool
	UsageAfterSeen   bool
	ID               string
	StepID           string
	ActiveStepType   string
	ActiveStepIndex  int
	StepIndex        int
	HasFunctionCall  bool
	LastFinishReason string
}

func ConvertInteractionsRequestToGemini(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	return convertInteractionsRequestToGemini(modelName, inputRawJSON, stream)

}

// convertInteractionsRequestToGemini also reports a user turn that was left empty
// because its only attachment has no Gemini equivalent.
func convertInteractionsRequestToGemini(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	root := util.ParseGJSONBytesNoCopy(inputRawJSON)
	outDoc := ojson.NewDocString(`{"model":"","contents":[]}`)
	if modelName != "" && root.Get("model").Exists() {
		_ = outDoc.Set("model", modelName)
	}
	copyInteractionsSystemInstructionDoc(outDoc, root)
	copyInteractionsGenerationConfigDoc(outDoc, root)
	copyInteractionsResponseModalitiesDoc(outDoc, root)
	copyInteractionsToolsDoc(outDoc, root)
	copyInteractionsToolChoiceDoc(outDoc, root)
	copyInteractionsServiceTierDoc(outDoc, root)
	contentItems := translatorcommon.NewRawArrayItems(root.Get("input.#").Int())
	errInput := appendInteractionsInput(&contentItems, root.Get("input"))
	contentItems = translatorcommon.MergeAdjacentGeminiUserContents(contentItems)
	translatorcommon.SetRawArrayItemsDoc(outDoc, "contents", contentItems)
	return outDoc.Bytes(), errInput
}

func ConvertGeminiRequestToInteractions(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	return convertGeminiRequestToInteractions(modelName, inputRawJSON, stream)

}

// convertGeminiRequestToInteractions also reports a user turn that was left empty
// because its only part could not be carried over to Interactions.
func convertGeminiRequestToInteractions(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	var drops translatorcommon.UserTurnDrops
	root := util.ParseGJSONBytesNoCopy(inputRawJSON)
	outDoc := ojson.NewDocString(`{"model":"","input":[]}`)
	_ = outDoc.Set("model", modelName)
	copyGeminiSystemInstructionToInteractionsDoc(outDoc, root)
	copyGeminiGenerationConfigToInteractionsDoc(outDoc, root)
	copyGeminiToolsToInteractionsDoc(outDoc, root)
	copyGeminiToolConfigToInteractionsDoc(outDoc, root)
	contents := root.Get("contents")
	toolIDPlan := buildGeminiInteractionsToolIDPlan(contents)
	inputItems := translatorcommon.NewRawArrayItems(root.Get("contents.#").Int())
	contents.ForEach(func(_, content ojson.Result) bool {
		role := content.Get("role").String()
		stepType := "user_input"
		if role == "model" {
			stepType = "model_output"
		}
		// Counts what this turn sends; empty text is not sendable.
		sendable := 0
		var pendingThoughtSummary [][]byte
		flushPendingThought := func(sig string) {
			if len(pendingThoughtSummary) == 0 && sig == "" {
				return
			}
			stepDoc := ojson.NewDocString(`{"type":"thought"}`)
			if sig != "" {
				_ = stepDoc.Set("signature", sig)
			}
			if len(pendingThoughtSummary) > 0 {
				translatorcommon.SetRawArrayItemsDoc(stepDoc, "summary", pendingThoughtSummary)
			}
			inputItems = append(inputItems, stepDoc.Bytes())
			pendingThoughtSummary = nil
		}
		content.Get("parts").ForEach(func(_, part ojson.Result) bool {
			if fc := translatorcommon.GeminiPartFunctionCall(part); fc.Exists() {
				mergedPendingSig := false
				if len(pendingThoughtSummary) > 0 {
					if fcSig := interactionsThoughtSignature(part); fcSig != "" {
						flushPendingThought(fcSig)
						mergedPendingSig = true
					} else {
						flushPendingThought("")
					}
				}
				callID := toolIDPlan.nextCallID()
				for _, step := range geminiRequestFunctionCallToInteractionsSteps(part, fc, callID) {
					if len(step) == 0 {
						continue
					}
					if mergedPendingSig && ojson.GetBytesNoCopy(step, "type").String() == "thought" {
						continue
					}
					inputItems = append(inputItems, step)
					sendable++
				}
				return true
			}
			if fr := translatorcommon.GeminiPartFunctionResponse(part); fr.Exists() {
				flushPendingThought("")
				callID := toolIDPlan.nextResultCallID()
				if step := geminiRequestFunctionResultToInteractionsStep(fr, callID); len(step) > 0 {
					inputItems = append(inputItems, step)
					sendable++
				}
				return true
			}
			if text := part.Get("text"); text.Exists() && text.String() == "" {
				sig := interactionsThoughtSignature(part)
				if role == "model" {
					if sig != "" {
						flushPendingThought(sig)
						return true
					}
					if part.Get("thought").Bool() && len(pendingThoughtSummary) > 0 {
						return true
					}
				}
				if part.Get("thought").Bool() || sig != "" {
					inputItems = append(inputItems, geminiThoughtStepJSON(sig, ""))
				}
				return true
			}
			item := geminiPartToInteractionsContent(part)
			if len(item) == 0 {
				if role == "model" {
					if sig := interactionsThoughtSignature(part); sig != "" {
						flushPendingThought(sig)
					}
				} else if geminiPartFileData(part).Exists() {
					drops.Drop("fileData")
				}
				return true
			}
			if part.Get("thought").Bool() && role == "model" {
				pendingThoughtSummary = append(pendingThoughtSummary, item)
				if sig := interactionsThoughtSignature(part); sig != "" {
					flushPendingThought(sig)
				}
				sendable++
				return true
			}
			flushPendingThought("")
			stepDoc := ojson.NewDocString(`{"type":"","content":[]}`)
			_ = stepDoc.Set("type", stepType)
			translatorcommon.SetRawArrayItemsDoc(stepDoc, "content", [][]byte{item})
			inputItems = append(inputItems, stepDoc.Bytes())
			if role == "model" {
				if sig := interactionsThoughtSignature(part); sig != "" {
					inputItems = append(inputItems, geminiThoughtStepJSON(sig, ""))
				}
			}
			sendable++
			return true
		})
		flushPendingThought("")
		if role != "model" {
			drops.EndTurn(sendable)
		}
		return true
	})
	translatorcommon.SetRawArrayItemsDoc(outDoc, "input", inputItems)
	_ = outDoc.Set("stream", stream)
	return outDoc.Bytes(), drops.Err()
}

func copyGeminiSystemInstructionToInteractionsDoc(outDoc *ojson.Doc, root ojson.Result) {
	sys := root.Get("systemInstruction")
	if !sys.Exists() {
		sys = root.Get("system_instruction")
	}
	text := geminiSystemInstructionText(sys)
	if text == "" {
		return
	}
	_ = outDoc.Set("system_instruction", text)
}

func geminiSystemInstructionText(sys ojson.Result) string {
	if !sys.Exists() {
		return ""
	}
	if sys.Type == ojson.String {
		return sys.String()
	}
	if text := sys.Get("text"); text.Exists() && text.Type == ojson.String {
		return text.String()
	}
	parts := sys.Get("parts")
	if !parts.Exists() || !parts.IsArray() {
		return ""
	}
	var builder strings.Builder
	parts.ForEach(func(_, part ojson.Result) bool {
		text := part.Get("text").String()
		if text == "" {
			return true
		}
		if builder.Len() > 0 {
			builder.WriteByte('\n')
		}
		builder.WriteString(text)
		return true
	})
	return builder.String()
}

func normalizeGeminiThinkingConfigForInteractionsDoc(outDoc *ojson.Doc, genCfg ojson.Result) {
	if level := firstExistingPath(genCfg, []string{
		"thinking_config.thinking_level",
		"thinkingConfig.thinkingLevel",
		"thinkingConfig.thinking_level",
	}); level.Exists() {
		_ = outDoc.Set("generation_config.thinking_level", strings.ToLower(strings.TrimSpace(level.String())))
	}
	if budget := firstExistingPath(genCfg, []string{
		"thinking_config.thinking_budget",
		"thinkingConfig.thinkingBudget",
		"thinkingConfig.thinking_budget",
	}); budget.Exists() {
		_ = outDoc.SetRaw("generation_config.thinking_budget", budget.Raw)
	}
	if !genCfg.Get("thinking_summaries").Exists() {
		if include := firstExistingPath(genCfg, []string{
			"thinking_config.include_thoughts",
			"thinking_config.includeThoughts",
			"thinkingConfig.include_thoughts",
			"thinkingConfig.includeThoughts",
		}); include.Exists() {
			summary := "none"
			if include.Bool() {
				summary = "auto"
			}
			_ = outDoc.Set("generation_config.thinking_summaries", summary)
		}
	}
}

func copyGeminiGenerationConfigToInteractionsDoc(outDoc *ojson.Doc, root ojson.Result) {
	genCfg := root.Get("generationConfig")
	if !genCfg.Exists() {
		genCfg = root.Get("generation_config")
	}
	if !genCfg.Exists() {
		return
	}
	converted := convertCamelCaseKeysToSnakeCase([]byte(genCfg.Raw))
	_ = outDoc.SetRawBytes("generation_config", converted)
	normalizeGeminiThinkingConfigForInteractionsDoc(outDoc, util.ParseGJSONBytesNoCopy(converted))
	normalizeGeminiResponseFormatForInteractionsDoc(outDoc, genCfg)
}

func normalizeGeminiResponseFormatForInteractionsDoc(outDoc *ojson.Doc, genCfg ojson.Result) {
	if outDoc == nil || !genCfg.Exists() {
		return
	}

	var modalities []string
	seenModalities := make(map[string]bool)
	mods := firstExistingPath(genCfg, []string{"responseModalities", "response_modalities"})
	if mods.Exists() && mods.IsArray() {
		mods.ForEach(func(_, mod ojson.Result) bool {
			normalized := strings.ToLower(strings.TrimSpace(mod.String()))
			if normalized == "" || seenModalities[normalized] {
				return true
			}
			seenModalities[normalized] = true
			modalities = append(modalities, normalized)
			return true
		})
	}

	imageCfg := firstExistingPath(genCfg, []string{"imageConfig", "image_config"})
	hasImageCfg := imageCfg.Exists() && imageCfg.IsObject()
	mimeType := strings.TrimSpace(firstExistingPath(genCfg, []string{"responseMimeType", "response_mime_type"}).String())
	schema := firstExistingPath(genCfg, []string{"responseJsonSchema", "response_json_schema", "responseSchema", "response_schema"})
	hasTextFormat := mimeType != "" || schema.Exists()

	if len(modalities) > 0 || hasImageCfg || hasTextFormat {
		buildImageEntry := func() []byte {
			entryDoc := ojson.NewDocString(`{"type":"image"}`)
			if hasImageCfg && len(imageCfg.Map()) > 0 {
				converted := convertCamelCaseKeysToSnakeCase([]byte(imageCfg.Raw))
				util.ParseGJSONBytesNoCopy(converted).ForEach(func(key, value ojson.Result) bool {
					k := strings.TrimSpace(key.String())
					if k == "" || k == "type" {
						return true
					}
					_ = entryDoc.SetRaw(k, value.Raw)
					return true
				})
			}
			return entryDoc.Bytes()
		}

		buildTextEntry := func() []byte {
			entryDoc := ojson.NewDocString(`{"type":"text"}`)
			if mimeType != "" {
				_ = entryDoc.Set("mime_type", mimeType)
			}
			if schema.Exists() {
				_ = entryDoc.SetRaw("schema", util.NormalizeJSONSchemaNumericConstraints(schema.Raw))
			}
			return entryDoc.Bytes()
		}

		var entries [][]byte
		addedImage := false
		addedText := false
		for _, mod := range modalities {
			switch mod {
			case "image":
				entries = append(entries, buildImageEntry())
				addedImage = true
			case "text":
				entries = append(entries, buildTextEntry())
				addedText = true
			default:
				entryDoc := ojson.NewDocString(`{"type":""}`)
				_ = entryDoc.Set("type", mod)
				entries = append(entries, entryDoc.Bytes())
			}
		}
		if hasTextFormat && !addedText {
			entries = append(entries, buildTextEntry())
		}
		if hasImageCfg && !addedImage {
			entries = append(entries, buildImageEntry())
		}
		if len(entries) == 1 {
			_ = outDoc.SetRawBytes("response_format", entries[0])
		} else if len(entries) > 1 {
			translatorcommon.SetRawArrayItemsDoc(outDoc, "response_format", entries)
		}
	}

	for _, path := range []string{
		"generation_config.response_modalities",
		"generation_config.image_config",
		"generation_config.response_mime_type",
		"generation_config.response_schema",
		"generation_config.response_json_schema",
	} {
		_ = util.DeleteJSONDocIfExists(outDoc, path)
	}
	if genNode := outDoc.Get("generation_config"); genNode.Exists() && genNode.IsObject() && len(genNode.Map()) == 0 {
		_ = outDoc.Delete("generation_config")
	}
}

func firstExistingPath(root ojson.Result, paths []string) ojson.Result {
	for _, path := range paths {
		if value := root.Get(path); value.Exists() {
			return value
		}
	}
	return ojson.Result{}
}

func firstNonNullPath(root ojson.Result, paths []string) ojson.Result {
	for _, path := range paths {
		if value := root.Get(path); value.Exists() && value.Type != ojson.Null {
			return value
		}
	}
	return ojson.Result{}
}

func firstObjectPath(root ojson.Result, paths []string) ojson.Result {
	for _, path := range paths {
		if value := root.Get(path); value.Exists() && value.IsObject() {
			return value
		}
	}
	return ojson.Result{}
}

func buildInteractionsFunctionToolFromGemini(node ojson.Result) []byte {
	entryDoc := ojson.NewDocString(`{"type":"function","name":""}`)
	_ = entryDoc.Set("name", node.Get("name").String())
	if desc := node.Get("description"); desc.Exists() {
		_ = entryDoc.Set("description", desc.String())
	}
	if params := firstNonNullPath(node, []string{"parametersJsonSchema", "parameters_json_schema", "parameters"}); params.Exists() {
		_ = entryDoc.SetRaw("parameters", params.Raw)
		normalizeGeminiFunctionParametersJSONSchemaDoc(entryDoc, "parameters")
	}
	return entryDoc.Bytes()
}

func copyGeminiToolsToInteractionsDoc(outDoc *ojson.Doc, root ojson.Result) {
	tools := root.Get("tools")
	if !tools.Exists() {
		return
	}
	if !tools.IsArray() {
		_ = outDoc.SetRaw("tools", tools.Raw)
		return
	}
	var normalizedItems [][]byte
	appendBuiltin := func(toolType string, cfg ojson.Result) {
		if raw, errMarshal := json.Marshal(geminiBuiltinToolToInteractionsEntry(toolType, cfg)); errMarshal == nil {
			normalizedItems = append(normalizedItems, raw)
		}
	}
	tools.ForEach(func(_, tool ojson.Result) bool {
		if uc := firstExistingPath(tool, []string{"urlContext", "url_context"}); uc.Exists() {
			appendBuiltin("url_context", uc)
		}
		if ce := firstExistingPath(tool, []string{"codeExecution", "code_execution"}); ce.Exists() {
			appendBuiltin("code_execution", ce)
		}
		if gs := firstExistingPath(tool, []string{"googleSearch", "google_search"}); gs.Exists() {
			appendBuiltin("google_search", gs)
		}
		if name := tool.Get("name"); name.Exists() {
			normalizedItems = append(normalizedItems, buildInteractionsFunctionToolFromGemini(tool))
			return true
		}
		decls := tool.Get("functionDeclarations")
		if !decls.Exists() {
			decls = tool.Get("function_declarations")
		}
		decls.ForEach(func(_, decl ojson.Result) bool {
			if decl.Get("name").Exists() {
				normalizedItems = append(normalizedItems, buildInteractionsFunctionToolFromGemini(decl))
			}
			return true
		})
		return true
	})
	if len(normalizedItems) == 0 {
		_ = outDoc.SetRaw("tools", tools.Raw)
		return
	}
	translatorcommon.SetRawArrayItemsDoc(outDoc, "tools", normalizedItems)
}

func geminiBuiltinToolToInteractionsEntry(toolType string, cfg ojson.Result) map[string]any {
	entry := map[string]any{"type": toolType}
	if !cfg.IsObject() || len(cfg.Map()) == 0 {
		return entry
	}
	cfg.ForEach(func(key, value ojson.Result) bool {
		snakeKey := toSnakeCase(strings.TrimSpace(key.String()))
		if snakeKey == "" || snakeKey == "type" {
			return true
		}
		if toolType == "google_search" && snakeKey == "search_types" {
			searchTypes := geminiSearchTypesToInteractions(value)
			if len(searchTypes) > 0 {
				entry["search_types"] = searchTypes
			}
			return true
		}
		if value.IsObject() || value.IsArray() {
			entry[snakeKey] = json.RawMessage(convertCamelCaseKeysToSnakeCase([]byte(value.Raw)))
		} else {
			entry[snakeKey] = json.RawMessage(value.Raw)
		}
		return true
	})
	return entry
}

func geminiSearchTypesToInteractions(value ojson.Result) []string {
	var searchTypes []string
	if value.IsObject() {
		value.ForEach(func(key, item ojson.Result) bool {
			if item.Type == ojson.Null {
				return true
			}
			if normalized := toSnakeCase(strings.TrimSpace(key.String())); normalized != "" {
				searchTypes = append(searchTypes, normalized)
			}
			return true
		})
		return searchTypes
	}
	if value.IsArray() {
		value.ForEach(func(_, item ojson.Result) bool {
			if normalized := toSnakeCase(strings.TrimSpace(item.String())); normalized != "" {
				searchTypes = append(searchTypes, normalized)
			}
			return true
		})
	}
	return searchTypes
}

func geminiPartToInteractionsContent(part ojson.Result) []byte {
	if text := part.Get("text"); text.Exists() {
		item := []byte(`{"type":"text","text":""}`)
		item, _ = ojson.SetBytes(item, "text", text.String())
		return item
	}
	if inline := part.Get("inlineData"); inline.Exists() {
		mimeType := inline.Get("mimeType").String()
		if mimeType == "" {
			mimeType = inline.Get("mime_type").String()
		}
		return geminiInlineDataToInteractionsContent(mimeType, inline.Get("data").String())
	}
	if inline := part.Get("inline_data"); inline.Exists() {
		return geminiInlineDataToInteractionsContent(inline.Get("mime_type").String(), inline.Get("data").String())
	}
	if fileData := geminiPartFileData(part); fileData.Exists() {
		return geminiFileDataToInteractionsContent(fileData)
	}
	return nil
}

// geminiPartFileData returns the fileData object of a Gemini part in either spelling.
func geminiPartFileData(part ojson.Result) ojson.Result {
	if fileData := part.Get("fileData"); fileData.Exists() {
		return fileData
	}
	return part.Get("file_data")
}

func ConvertGeminiResponseToInteractionsStream(ctx context.Context, modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	_ = ctx
	// Vertex stream paths pass SSE lines, while the Gemini executor passes bare payloads.
	rawJSON = bytes.TrimSpace(rawJSON)
	if after, ok := bytes.CutPrefix(rawJSON, []byte("data:")); ok {
		rawJSON = bytes.TrimSpace(after)
	}
	if len(rawJSON) == 0 || rawJSON[0] == ':' || bytes.HasPrefix(rawJSON, []byte("event:")) || bytes.HasPrefix(rawJSON, []byte("id:")) || bytes.HasPrefix(rawJSON, []byte("retry:")) {
		return nil
	}
	if *param == nil {
		*param = &StreamState{ID: fmt.Sprintf("interaction_%d", time.Now().UnixNano())}
	}
	st := (*param).(*StreamState)
	if bytes.Equal(rawJSON, []byte("[DONE]")) {
		var out [][]byte
		if !st.Completed {
			out = appendInteractionsStepStop(out, st)
			completedRoot := ojson.Result{}
			if st.HasPendingUsage {
				completedRoot = st.PendingUsage
			}
			out = appendInteractionsCompleted(out, st, modelName, completedRoot)
		}
		return appendInteractionsDone(out, st)
	}
	root := unwrapGeminiInteractionsResponse(util.ParseGJSONBytesNoCopy(rawJSON))
	var out [][]byte
	if !st.Started {
		if rid := geminiInteractionsResponseID(root); rid != "" {
			st.ID = strings.Clone(rid)
		}
		out = appendInteractionsCreated(out, st, modelName)
		out = appendInteractionsStatusUpdate(out, st)
		st.Started = true
	}
	root.Get("candidates.0.content.parts").ForEach(func(_, part ojson.Result) bool {
		out = appendGeminiPartToInteractionsStream(out, st, part)
		return true
	})
	finishReason := geminiInteractionsFinishReason(root)
	hasFinish := finishReason != ""
	if hasFinish {
		st.LastFinishReason = strings.Clone(finishReason)
	}
	root = restoreInteractionsGeminiUsageMetadata(root)
	frameHasUsage := hasInteractionsGeminiStreamUsage(root)
	if frameHasUsage {
		st.PendingUsage = ojson.Parse(strings.Clone(root.Raw))
		st.HasPendingUsage = true
		if st.Finished {
			st.UsageAfterSeen = true
		}
	}
	if hasFinish && !st.Finished {
		out = appendInteractionsStepStop(out, st)
		st.Finished = true
		if frameHasUsage {
			st.UsageAfterSeen = true
		}
	}
	// Complete only on usage observed at or after the finish frame. Usage
	// cached from earlier content frames is a fallback for the explicit
	// [DONE] terminator, not a completion trigger: a later frame may still
	// carry the final usage.
	if st.UsageAfterSeen && st.Finished && !st.Completed {
		out = appendInteractionsCompleted(out, st, modelName, st.PendingUsage)
		out = appendInteractionsDone(out, st)
	}
	return out
}

// restoreInteractionsGeminiUsageMetadata renames cpaUsageMetadata back to
// usageMetadata. Executors rename non-terminal usage before translation, so
// the filtered spelling must be restored for usage detection and output.
func restoreInteractionsGeminiUsageMetadata(root ojson.Result) ojson.Result {
	if !root.Get("usageMetadata").Exists() && !root.Get("usage_metadata").Exists() {
		if cpaUsage := root.Get("cpaUsageMetadata"); cpaUsage.Exists() {
			doc := ojson.NewDocString(root.Raw)
			_ = doc.SetRaw("usageMetadata", cpaUsage.Raw)
			_ = doc.Delete("cpaUsageMetadata")
			return util.ParseGJSONBytesNoCopy(doc.Bytes())
		}
	}
	return root
}

func hasInteractionsGeminiStreamUsage(root ojson.Result) bool {
	usage := root.Get("usageMetadata")
	if !usage.Exists() {
		usage = root.Get("usage_metadata")
	}
	if !usage.Exists() {
		usage = root.Get("cpaUsageMetadata")
	}
	if !usage.Exists() {
		return false
	}
	for _, path := range []string{
		"promptTokenCount",
		"candidatesTokenCount",
		"totalTokenCount",
		"thoughtsTokenCount",
		"cachedContentTokenCount",
		"prompt_token_count",
		"candidates_token_count",
		"total_token_count",
		"thoughts_token_count",
		"cached_content_token_count",
	} {
		if usage.Get(path).Exists() {
			return true
		}
	}
	return false
}

func appendInteractionsCreated(out [][]byte, st *StreamState, modelName string) [][]byte {
	createdDoc := ojson.NewDocString(`{"interaction":{"id":"","status":"in_progress","object":"interaction","model":""},"event_type":"interaction.created"}`)
	_ = createdDoc.Set("interaction.id", st.ID)
	_ = createdDoc.Set("interaction.model", modelName)
	return append(out, translatorcommon.SSEEventData("interaction.created", createdDoc.Bytes()))
}

func appendInteractionsStatusUpdate(out [][]byte, st *StreamState) [][]byte {
	statusUpdate := []byte(`{"interaction_id":"","status":"in_progress","event_type":"interaction.status_update"}`)
	statusUpdate, _ = ojson.SetBytes(statusUpdate, "interaction_id", st.ID)
	return append(out, translatorcommon.SSEEventData("interaction.status_update", statusUpdate))
}

func unwrapGeminiInteractionsResponse(root ojson.Result) ojson.Result {
	if resp := root.Get("response"); resp.Exists() && resp.IsObject() {
		if resp.Get("candidates").Exists() || resp.Get("responseId").Exists() || resp.Get("response_id").Exists() || resp.Get("usageMetadata").Exists() || resp.Get("usage_metadata").Exists() || resp.Get("cpaUsageMetadata").Exists() {
			return resp
		}
	}
	return root
}

func geminiInteractionsResponseID(root ojson.Result) string {
	if id := strings.TrimSpace(root.Get("responseId").String()); id != "" {
		return id
	}
	return strings.TrimSpace(root.Get("response_id").String())
}

func geminiInteractionsFinishReason(root ojson.Result) string {
	if fr := strings.TrimSpace(root.Get("candidates.0.finishReason").String()); fr != "" {
		return fr
	}
	return strings.TrimSpace(root.Get("candidates.0.finish_reason").String())
}

func geminiInteractionsTerminalStatus(finishReason string, hasFunctionCall bool) string {
	switch strings.ToUpper(strings.TrimSpace(finishReason)) {
	case "", "STOP":
		if hasFunctionCall {
			return "requires_action"
		}
		return "completed"
	case "MAX_TOKENS":
		return "incomplete"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "MALFORMED_FUNCTION_CALL", "MALFORMED_RESPONSE", "UNEXPECTED_TOOL_CALL":
		return "failed"
	default:
		return "completed"
	}
}

func appendInteractionsCompleted(out [][]byte, st *StreamState, modelName string, root ojson.Result) [][]byte {
	now := time.Now().UTC().Format(time.RFC3339)
	completedDoc := ojson.NewDocString(`{"interaction":{"id":"","status":"completed","usage":{},"created":"","updated":"","service_tier":"standard","object":"interaction","model":""},"event_type":"interaction.completed"}`)
	_ = completedDoc.Set("interaction.id", st.ID)
	_ = completedDoc.Set("interaction.status", geminiInteractionsTerminalStatus(st.LastFinishReason, st.HasFunctionCall))
	_ = completedDoc.Set("interaction.created", now)
	_ = completedDoc.Set("interaction.updated", now)
	_ = completedDoc.Set("interaction.model", modelName)
	if root.Exists() {
		setInteractionsStreamUsageFromGeminiDoc(completedDoc, "interaction.usage", root)
	}
	out = append(out, translatorcommon.SSEEventData("interaction.completed", completedDoc.Bytes()))
	st.Completed = true
	return out
}

func appendInteractionsDone(out [][]byte, st *StreamState) [][]byte {
	if st.Done {
		return out
	}
	out = append(out, translatorcommon.SSEEventData("done", []byte("[DONE]")))
	st.Done = true
	return out
}

func convertGeminiResponseToInteractionsNonStreamDirect(modelName string, originalRequestRawJSON, requestRawJSON, rawJSON []byte) []byte {
	_ = originalRequestRawJSON
	_ = requestRawJSON
	root := unwrapGeminiInteractionsResponse(util.ParseGJSONBytesNoCopy(rawJSON))
	outDoc := ojson.NewDocString(`{"id":"","object":"interaction","status":"completed","model":"","steps":[]}`)
	id := geminiInteractionsResponseID(root)
	if id == "" {
		id = fmt.Sprintf("interaction_%d", time.Now().UnixNano())
	}
	_ = outDoc.Set("id", id)
	_ = outDoc.Set("model", modelName)
	var steps [][]byte
	hasFunctionCall := false
	root.Get("candidates.0.content.parts").ForEach(func(_, part ojson.Result) bool {
		for _, step := range geminiPartToInteractionsSteps(part) {
			if len(step) > 0 {
				if ojson.GetBytesNoCopy(step, "type").String() == "function_call" {
					hasFunctionCall = true
				}
				steps = append(steps, step)
			}
		}
		return true
	})
	_ = outDoc.Set("status", geminiInteractionsTerminalStatus(geminiInteractionsFinishReason(root), hasFunctionCall))
	if len(steps) > 0 {
		translatorcommon.SetRawArrayItemsDoc(outDoc, "steps", steps)
	}
	setInteractionsUsageFromGeminiDoc(outDoc, "usage", root)
	return outDoc.Bytes()
}

func copyInteractionsSystemInstructionDoc(outDoc *ojson.Doc, root ojson.Result) {
	sys := root.Get("system_instruction")
	if !sys.Exists() {
		return
	}
	if sys.Type == ojson.String {
		instr := []byte(`{"parts":[{"text":""}]}`)
		instr, _ = ojson.SetBytes(instr, "parts.0.text", sys.String())
		_ = outDoc.SetRawBytes("systemInstruction", instr)
		return
	}
	if text := sys.Get("text"); text.Exists() && !sys.Get("parts").Exists() {
		instr := []byte(`{"parts":[{"text":""}]}`)
		instr, _ = ojson.SetBytes(instr, "parts.0.text", text.String())
		_ = outDoc.SetRawBytes("systemInstruction", instr)
		return
	}
	_ = outDoc.SetRaw("systemInstruction", sys.Raw)
}

func copyInteractionsGenerationConfigDoc(outDoc *ojson.Doc, root ojson.Result) {
	cfg := root.Get("generation_config")
	if !cfg.Exists() {
		cfg = root.Get("generationConfig")
		if !cfg.Exists() {
			return
		}
		_ = outDoc.SetRaw("generationConfig", cfg.Raw)
		normalizeInteractionsGenerationConfigDoc(outDoc, cfg)
		return
	}
	converted := convertSnakeCaseKeysToCamelCase([]byte(cfg.Raw))
	_ = outDoc.SetRawBytes("generationConfig", converted)
	normalizeInteractionsGenerationConfigDoc(outDoc, util.ParseGJSONBytesNoCopy(converted))
}

func normalizeInteractionsGenerationConfigDoc(outDoc *ojson.Doc, genCfg ojson.Result) {
	if toolChoice := genCfg.Get("toolChoice"); toolChoice.Exists() {
		_ = outDoc.Delete("generationConfig.toolChoice")
	}
	if toolChoice := genCfg.Get("tool_choice"); toolChoice.Exists() {
		_ = outDoc.Delete("generationConfig.tool_choice")
	}
	if thinkingLevel := genCfg.Get("thinkingLevel"); thinkingLevel.Exists() {
		_ = outDoc.SetRaw("generationConfig.thinkingConfig.thinkingLevel", thinkingLevel.Raw)
		_ = outDoc.Delete("generationConfig.thinkingLevel")
	}
	if thinkingBudget := genCfg.Get("thinkingBudget"); thinkingBudget.Exists() {
		_ = outDoc.SetRaw("generationConfig.thinkingConfig.thinkingBudget", thinkingBudget.Raw)
		_ = outDoc.Delete("generationConfig.thinkingBudget")
	}
	if includeThoughts := genCfg.Get("includeThoughts"); includeThoughts.Exists() {
		_ = outDoc.SetRaw("generationConfig.thinkingConfig.includeThoughts", includeThoughts.Raw)
		_ = outDoc.Delete("generationConfig.includeThoughts")
	}
	if summaries := genCfg.Get("thinkingSummaries"); summaries.Exists() {
		if includeThoughts, ok := interactionsThinkingSummariesIncludeThoughts(summaries); ok {
			_ = outDoc.Set("generationConfig.thinkingConfig.includeThoughts", includeThoughts)
		}
		_ = outDoc.Delete("generationConfig.thinkingSummaries")
	}
	if genNode := outDoc.Get("generationConfig"); genNode.Exists() && genNode.IsObject() && len(genNode.Map()) == 0 {
		_ = outDoc.Delete("generationConfig")
	}
}

func interactionsThinkingSummariesIncludeThoughts(summary ojson.Result) (bool, bool) {
	if summary.Type != ojson.String {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(summary.String())) {
	case "auto":
		return true, true
	case "none":
		return false, true
	default:
		return false, false
	}
}

func copyInteractionsResponseModalitiesDoc(outDoc *ojson.Doc, root ojson.Result) {
	mods := root.Get("response_modalities")
	if !mods.Exists() {
		mods = root.Get("responseModalities")
	}
	if !mods.Exists() || !mods.IsArray() {
		return
	}
	var responseMods []string
	mods.ForEach(func(_, mod ojson.Result) bool {
		switch strings.ToLower(strings.TrimSpace(mod.String())) {
		case "text":
			responseMods = append(responseMods, "TEXT")
		case "image":
			responseMods = append(responseMods, "IMAGE")
		case "audio":
			responseMods = append(responseMods, "AUDIO")
		}
		return true
	})
	if len(responseMods) > 0 {
		_ = outDoc.Set("generationConfig.responseModalities", responseMods)
	}
}

// normalizeGeminiFunctionCallingMode maps a Gemini FunctionCallingConfig.mode
// (string enum or ProtoJSON integer enum 0..4) to its canonical lowercase
// Interactions tool_choice mode ("auto", "any", "none", "validated").
// Unspecified values return ("", true) to distinguish from unknown values ("", false).
func normalizeGeminiFunctionCallingMode(mode ojson.Result) (string, bool) {
	if !mode.Exists() || mode.Type == ojson.Null {
		return "", true
	}
	switch mode.Type {
	case ojson.String:
		switch strings.ToUpper(strings.TrimSpace(mode.String())) {
		case "", "MODE_UNSPECIFIED", "0":
			return "", true
		case "AUTO", "1":
			return "auto", true
		case "ANY", "2":
			return "any", true
		case "NONE", "3":
			return "none", true
		case "VALIDATED", "4":
			return "validated", true
		default:
			return "", false
		}
	case ojson.Number:
		switch strings.TrimSpace(mode.Raw) {
		case "0":
			return "", true
		case "1":
			return "auto", true
		case "2":
			return "any", true
		case "3":
			return "none", true
		case "4":
			return "validated", true
		default:
			return "", false
		}
	default:
		return "", false
	}
}

func normalizeInteractionsToolChoiceMode(mode ojson.Result) (string, bool) {
	if !mode.Exists() || mode.Type == ojson.Null {
		return "", true
	}
	if mode.Type != ojson.String {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(mode.String())) {
	case "":
		return "", true
	case "none":
		return "NONE", true
	case "auto":
		return "AUTO", true
	case "required", "any":
		return "ANY", true
	case "validated":
		return "VALIDATED", true
	default:
		return "", false
	}
}

func extractToolNameList(node ojson.Result) []string {
	if !node.Exists() || !node.IsArray() {
		return nil
	}
	var names []string
	node.ForEach(func(_, item ojson.Result) bool {
		if item.Type != ojson.String {
			return true
		}
		if name := strings.TrimSpace(item.String()); name != "" {
			names = append(names, name)
		}
		return true
	})
	return names
}

func geminiBuiltinToolKey(name string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "google_search", "web_search", "googlesearch":
		return "googleSearch", true
	case "url_context", "urlcontext":
		return "urlContext", true
	case "code_execution", "codeexecution":
		return "codeExecution", true
	case "google_maps", "googlemaps":
		return "googleMaps", true
	case "file_search", "filesearch":
		return "fileSearch", true
	case "computer_use", "computeruse":
		return "computerUse", true
	case "mcp_server", "mcpserver":
		return "mcpServer", true
	default:
		return "", false
	}
}

func geminiDocDeclaredFunctionNames(outDoc *ojson.Doc) map[string]struct{} {
	tools := outDoc.Get("tools")
	if !tools.Exists() || !tools.IsArray() {
		return nil
	}
	var declared map[string]struct{}
	tools.ForEach(func(_, entry ojson.Result) bool {
		decls := entry.Get("functionDeclarations")
		if !decls.Exists() || !decls.IsArray() {
			return true
		}
		decls.ForEach(func(_, decl ojson.Result) bool {
			if name := strings.TrimSpace(decl.Get("name").String()); name != "" {
				if declared == nil {
					declared = make(map[string]struct{})
				}
				declared[name] = struct{}{}
			}
			return true
		})
		return true
	})
	return declared
}

// partitionInteractionsAllowedTools separates function names eligible for Gemini's
// functionDeclarations / allowedFunctionNames from built-in Interactions tool names
// mapped to their Gemini GenerateContent tool keys (googleSearch, urlContext, etc.).
func partitionInteractionsAllowedTools(outDoc *ojson.Doc, allowedNames []string) (functionNames []string, allowedBuiltinKeys map[string]struct{}) {
	declaredFuncs := geminiDocDeclaredFunctionNames(outDoc)
	for _, name := range allowedNames {
		if _, isDeclaredFunc := declaredFuncs[name]; !isDeclaredFunc {
			if builtinKey, ok := geminiBuiltinToolKey(name); ok {
				if allowedBuiltinKeys == nil {
					allowedBuiltinKeys = make(map[string]struct{})
				}
				allowedBuiltinKeys[builtinKey] = struct{}{}
				continue
			}
		}
		functionNames = append(functionNames, name)
	}
	return functionNames, allowedBuiltinKeys
}

func copyGeminiToolConfigToInteractionsDoc(outDoc *ojson.Doc, root ojson.Result) {
	cfg := firstExistingPath(root, []string{
		"toolConfig.functionCallingConfig",
		"toolConfig.function_calling_config",
		"tool_config.functionCallingConfig",
		"tool_config.function_calling_config",
	})
	if !cfg.Exists() || !cfg.IsObject() {
		return
	}
	mode, known := normalizeGeminiFunctionCallingMode(cfg.Get("mode"))
	if !known {
		return
	}
	allowedNames := extractToolNameList(firstExistingPath(cfg, []string{
		"allowedFunctionNames",
		"allowed_function_names",
	}))
	if mode == "none" {
		_ = outDoc.Set("generation_config.tool_choice", "none")
		return
	}
	if len(allowedNames) > 0 {
		effectiveMode := mode
		if effectiveMode == "" {
			effectiveMode = "auto"
		}
		choiceDoc := ojson.NewDocString(`{"allowed_tools":{"mode":"","tools":[]}}`)
		_ = choiceDoc.Set("allowed_tools.mode", effectiveMode)
		_ = choiceDoc.Set("allowed_tools.tools", allowedNames)
		_ = outDoc.SetRawBytes("generation_config.tool_choice", choiceDoc.Bytes())
		return
	}
	if mode != "" {
		_ = outDoc.Set("generation_config.tool_choice", mode)
	}
}

func filterGeminiDocTools(outDoc *ojson.Doc, allowedFunctions []string, allowedBuiltinKeys map[string]struct{}, filterFunctions bool) (matchedFuncs int, matchedBuiltins int) {
	tools := outDoc.Get("tools")
	if !tools.Exists() || !tools.IsArray() {
		return 0, 0
	}
	allowedFuncSet := make(map[string]struct{}, len(allowedFunctions))
	for _, name := range allowedFunctions {
		allowedFuncSet[name] = struct{}{}
	}
	var filteredTools [][]byte
	tools.ForEach(func(_, entry ojson.Result) bool {
		if !entry.IsObject() {
			return true
		}
		if rawType := strings.TrimSpace(entry.Get("type").String()); rawType != "" && !entry.Get("functionDeclarations").Exists() {
			canonicalKey, ok := geminiBuiltinToolKey(rawType)
			if !ok {
				canonicalKey = rawType
			}
			if _, allowed := allowedBuiltinKeys[canonicalKey]; allowed {
				filteredTools = append(filteredTools, []byte(entry.Raw))
				matchedBuiltins++
			} else if _, allowedFn := allowedFuncSet[rawType]; allowedFn {
				filteredTools = append(filteredTools, []byte(entry.Raw))
				matchedBuiltins++
			}
			return true
		}
		entryDoc := ojson.NewDocString("{}")
		keptKeys := 0
		entry.ForEach(func(key, val ojson.Result) bool {
			k := key.String()
			if k == "functionDeclarations" && val.IsArray() {
				if !filterFunctions {
					val.ForEach(func(_, decl ojson.Result) bool {
						if _, ok := allowedFuncSet[strings.TrimSpace(decl.Get("name").String())]; ok {
							matchedFuncs++
						}
						return true
					})
					_ = entryDoc.SetRaw(k, val.Raw)
					keptKeys++
					return true
				}
				var keptDecls [][]byte
				val.ForEach(func(_, decl ojson.Result) bool {
					if _, ok := allowedFuncSet[strings.TrimSpace(decl.Get("name").String())]; ok {
						keptDecls = append(keptDecls, []byte(decl.Raw))
						matchedFuncs++
					}
					return true
				})
				if len(keptDecls) > 0 {
					translatorcommon.SetRawArrayItemsDoc(entryDoc, k, keptDecls)
					keptKeys++
				}
				return true
			}
			canonicalKey, ok := geminiBuiltinToolKey(k)
			if !ok {
				canonicalKey = k
			}
			if _, allowed := allowedBuiltinKeys[canonicalKey]; allowed {
				_ = entryDoc.SetRaw(k, val.Raw)
				keptKeys++
				matchedBuiltins++
			}
			return true
		})
		if keptKeys > 0 {
			filteredTools = append(filteredTools, entryDoc.Bytes())
		}
		return true
	})
	if len(filteredTools) > 0 {
		translatorcommon.SetRawArrayItemsDoc(outDoc, "tools", filteredTools)
	} else {
		_ = outDoc.Delete("tools")
	}
	return matchedFuncs, matchedBuiltins
}

func copyInteractionsToolChoiceDoc(outDoc *ojson.Doc, root ojson.Result) {
	toolChoice := translatorcommon.FindInteractionsToolChoice(root)
	if !toolChoice.Exists() {
		return
	}
	if toolChoice.Type == ojson.String {
		if mode, _ := normalizeInteractionsToolChoiceMode(toolChoice); mode != "" {
			_ = outDoc.Set("toolConfig.functionCallingConfig.mode", mode)
		}
		return
	}
	if !toolChoice.IsObject() {
		return
	}
	if allowedTools := firstExistingPath(toolChoice, []string{"allowed_tools", "allowedTools"}); allowedTools.Exists() && allowedTools.IsObject() {
		mode, known := normalizeInteractionsToolChoiceMode(allowedTools.Get("mode"))
		if !known {
			return
		}
		toolsField := allowedTools.Get("tools")
		hasToolsArray := toolsField.Exists() && toolsField.IsArray()
		allowedNames := extractToolNameList(toolsField)
		if mode == "" {
			if len(allowedNames) == 0 {
				if hasToolsArray {
					_ = outDoc.Delete("tools")
					_ = outDoc.Set("toolConfig.functionCallingConfig.mode", "NONE")
				}
				return
			}
			mode = "AUTO"
		}
		functionNames, allowedBuiltinKeys := partitionInteractionsAllowedTools(outDoc, allowedNames)
		switch mode {
		case "NONE":
			_ = outDoc.Set("toolConfig.functionCallingConfig.mode", "NONE")
		case "ANY", "VALIDATED":
			if hasToolsArray && len(allowedNames) == 0 {
				_ = outDoc.Delete("tools")
				_ = outDoc.Set("toolConfig.functionCallingConfig.mode", "NONE")
				return
			}
			if len(allowedNames) > 0 {
				if len(functionNames) == 0 && len(allowedBuiltinKeys) > 0 {
					_, matchedBuiltins := filterGeminiDocTools(outDoc, nil, allowedBuiltinKeys, true)
					if matchedBuiltins == 0 {
						_ = outDoc.Set("toolConfig.functionCallingConfig.mode", "NONE")
					}
					return
				}
				if outDoc.Get("tools").IsArray() {
					matchedFuncs, matchedBuiltins := filterGeminiDocTools(outDoc, functionNames, allowedBuiltinKeys, false)
					if matchedFuncs == 0 && matchedBuiltins == 0 {
						_ = outDoc.Set("toolConfig.functionCallingConfig.mode", "NONE")
						return
					}
				}
			}
			_ = outDoc.Set("toolConfig.functionCallingConfig.mode", mode)
			if len(functionNames) > 0 {
				_ = outDoc.Set("toolConfig.functionCallingConfig.allowedFunctionNames", functionNames)
			}
		case "AUTO":
			if hasToolsArray && len(allowedNames) == 0 {
				_ = outDoc.Delete("tools")
				_ = outDoc.Set("toolConfig.functionCallingConfig.mode", "NONE")
				return
			}
			if len(allowedNames) > 0 {
				matchedFuncs, matchedBuiltins := filterGeminiDocTools(outDoc, functionNames, allowedBuiltinKeys, true)
				if matchedFuncs == 0 && matchedBuiltins == 0 {
					_ = outDoc.Set("toolConfig.functionCallingConfig.mode", "NONE")
					return
				}
				if matchedFuncs == 0 && matchedBuiltins > 0 {
					return
				}
			}
			_ = outDoc.Set("toolConfig.functionCallingConfig.mode", "AUTO")
		}
		return
	}
	mode := ""
	var allowedNames []string
	toolType := strings.ToLower(strings.TrimSpace(toolChoice.Get("type").String()))
	switch toolType {
	case "none":
		mode = "NONE"
	case "auto":
		mode = "AUTO"
	case "required", "any":
		mode = "ANY"
	case "validated":
		mode = "VALIDATED"
	case "function":
		mode = "ANY"
		if name := strings.TrimSpace(toolChoice.Get("function.name").String()); name != "" {
			allowedNames = append(allowedNames, name)
		}
	case "tool":
		mode = "ANY"
		if name := strings.TrimSpace(toolChoice.Get("name").String()); name != "" {
			allowedNames = append(allowedNames, name)
		}
	}
	if mode == "" {
		return
	}
	_ = outDoc.Set("toolConfig.functionCallingConfig.mode", mode)
	if len(allowedNames) > 0 {
		_ = outDoc.Set("toolConfig.functionCallingConfig.allowedFunctionNames", allowedNames)
	}
}

func copyInteractionsServiceTierDoc(outDoc *ojson.Doc, root ojson.Result) {
	serviceTier := root.Get("service_tier")
	if !serviceTier.Exists() || serviceTier.Type != ojson.String {
		return
	}
	_ = outDoc.Set("service_tier", serviceTier.String())
}

func convertSnakeCaseKeysToCamelCase(raw []byte) []byte {
	root := util.ParseGJSONBytesNoCopy(raw)
	if !root.Exists() {
		return raw
	}
	return translatorcommon.ConvertJSONNodeKeys(root, toCamelCase)
}

func toCamelCase(s string) string {
	parts := strings.Split(s, "_")
	if len(parts) == 0 {
		return s
	}
	out := parts[0]
	for _, p := range parts[1:] {
		if p == "" {
			continue
		}
		out += strings.ToUpper(p[:1]) + p[1:]
	}
	return out
}

func convertCamelCaseKeysToSnakeCase(raw []byte) []byte {
	root := util.ParseGJSONBytesNoCopy(raw)
	if !root.Exists() {
		return raw
	}
	return translatorcommon.ConvertJSONNodeKeys(root, toSnakeCase)
}

func toSnakeCase(s string) string {
	var out strings.Builder
	for i, r := range s {
		if i > 0 && r >= 'A' && r <= 'Z' {
			out.WriteByte('_')
		}
		out.WriteRune(r)
	}
	return strings.ToLower(out.String())
}

func normalizeGeminiFunctionParametersJSONSchemaDoc(doc *ojson.Doc, path string) bool {
	changed := util.NormalizeJSONSchemaNumericConstraintsDoc(doc, path)
	if util.NormalizeJSONSchemaProtobufTypesDoc(doc, path) {
		changed = true
	}
	if util.StripDanglingJSONSchemaRefsDoc(doc, path) {
		changed = true
	}
	return changed
}

func normalizeGeminiFunctionDeclarationDoc(decl ojson.Result) []byte {
	if !decl.IsObject() {
		return []byte(decl.Raw)
	}
	pjs := decl.Get("parametersJsonSchema")
	pjsSnake := decl.Get("parameters_json_schema")
	protoParams := decl.Get("parameters")

	hasNonNullPJS := pjs.Exists() && pjs.Type != ojson.Null
	hasNonNullPJSSnake := pjsSnake.Exists() && pjsSnake.Type != ojson.Null

	// Preserve valid Gemini Protobuf Schema passthroughs (e.g. uppercase OBJECT/STRING
	// types or nullable:true without JSON-Schema-only keywords) on their native
	// parameters carrier instead of re-homing them onto parametersJsonSchema.
	if !hasNonNullPJS && !hasNonNullPJSSnake && protoParams.Exists() && protoParams.Type != ojson.Null && util.IsGeminiProtobufSchema(protoParams) {
		if !pjs.Exists() && !pjsSnake.Exists() {
			return []byte(decl.Raw)
		}
		declDoc := ojson.NewDocString(decl.Raw)
		_ = util.DeleteJSONDocIfExists(declDoc, "parametersJsonSchema")
		_ = util.DeleteJSONDocIfExists(declDoc, "parameters_json_schema")
		return declDoc.Bytes()
	}

	params := firstNonNullPath(decl, []string{"parametersJsonSchema", "parameters_json_schema", "parameters"})
	if !params.Exists() {
		if !pjs.Exists() && !pjsSnake.Exists() && !protoParams.Exists() {
			return []byte(decl.Raw)
		}
		declDoc := ojson.NewDocString(decl.Raw)
		_ = util.DeleteJSONDocIfExists(declDoc, "parameters")
		_ = util.DeleteJSONDocIfExists(declDoc, "parametersJsonSchema")
		_ = util.DeleteJSONDocIfExists(declDoc, "parameters_json_schema")
		return declDoc.Bytes()
	}

	declDoc := ojson.NewDocString(decl.Raw)
	mutated := false
	if protoParams.Exists() {
		_ = declDoc.Delete("parameters")
		mutated = true
	}
	if pjsSnake.Exists() {
		_ = declDoc.Delete("parameters_json_schema")
		mutated = true
	}
	if !hasNonNullPJS {
		_ = declDoc.SetRaw("parametersJsonSchema", params.Raw)
		mutated = true
	}
	if normalizeGeminiFunctionParametersJSONSchemaDoc(declDoc, "parametersJsonSchema") {
		mutated = true
	}
	if !mutated {
		return []byte(decl.Raw)
	}
	return declDoc.Bytes()
}

func normalizeGeminiFunctionDeclarationsArray(decls ojson.Result) []byte {
	items := translatorcommon.NewRawArrayItems(decls.Get("#").Int())
	decls.ForEach(func(_, decl ojson.Result) bool {
		items = append(items, normalizeGeminiFunctionDeclarationDoc(decl))
		return true
	})
	return translatorcommon.JoinRawArray(items)
}

func normalizeSnakeCaseGeminiBuiltinKeysDoc(itemDoc *ojson.Doc, tool ojson.Result) {
	for _, pair := range [][2]string{
		{"url_context", "urlContext"},
		{"code_execution", "codeExecution"},
		{"google_search", "googleSearch"},
		{"web_search", "googleSearch"},
	} {
		if v := tool.Get(pair[0]); v.Exists() {
			_ = itemDoc.SetRaw(pair[1], v.Raw)
			_ = itemDoc.Delete(pair[0])
		}
	}
}

func copyInteractionsToolsDoc(outDoc *ojson.Doc, root ojson.Result) {
	tools := root.Get("tools")
	if !tools.Exists() {
		return
	}
	if !tools.IsArray() {
		_ = outDoc.SetRaw("tools", tools.Raw)
		return
	}
	normalizedItems := make([][]byte, 0)
	tools.ForEach(func(_, tool ojson.Result) bool {
		if !tool.IsObject() {
			return true
		}
		toolType := tool.Get("type").String()
		if decls := tool.Get("functionDeclarations"); decls.Exists() {
			itemDoc := ojson.NewDocString(tool.Raw)
			if tool.Get("type").Exists() {
				_ = itemDoc.Delete("type")
			}
			if decls.IsArray() {
				_ = itemDoc.SetRawBytes("functionDeclarations", normalizeGeminiFunctionDeclarationsArray(decls))
			}
			normalizeSnakeCaseGeminiBuiltinKeysDoc(itemDoc, tool)
			normalizedItems = append(normalizedItems, itemDoc.Bytes())
			return true
		}
		switch toolType {
		case "url_context":
			itemDoc := ojson.NewDocString(`{"urlContext":{}}`)
			if uc := firstObjectPath(tool, []string{"url_context", "urlContext"}); uc.Exists() {
				_ = itemDoc.SetRaw("urlContext", uc.Raw)
			}
			normalizedItems = append(normalizedItems, itemDoc.Bytes())
		case "code_execution":
			itemDoc := ojson.NewDocString(`{"codeExecution":{}}`)
			if ce := firstObjectPath(tool, []string{"code_execution", "codeExecution"}); ce.Exists() {
				_ = itemDoc.SetRaw("codeExecution", ce.Raw)
			}
			normalizedItems = append(normalizedItems, itemDoc.Bytes())
		case "google_search", "web_search":
			itemDoc := ojson.NewDocString(`{"googleSearch":{}}`)
			if gs := firstObjectPath(tool, []string{"google_search", "googleSearch"}); gs.Exists() {
				_ = itemDoc.SetRaw("googleSearch", gs.Raw)
			}
			normalizedItems = append(normalizedItems, itemDoc.Bytes())
		default:
			if decls := tool.Get("function_declarations"); decls.Exists() && decls.IsArray() {
				itemDoc := ojson.NewDocString(tool.Raw)
				_ = itemDoc.Delete("function_declarations")
				if tool.Get("type").Exists() {
					_ = itemDoc.Delete("type")
				}
				_ = itemDoc.SetRawBytes("functionDeclarations", normalizeGeminiFunctionDeclarationsArray(decls))
				normalizeSnakeCaseGeminiBuiltinKeysDoc(itemDoc, tool)
				normalizedItems = append(normalizedItems, itemDoc.Bytes())
			} else if name := tool.Get("name"); name.Exists() {
				declDoc := ojson.NewDocString(`{}`)
				_ = declDoc.Set("name", name.String())
				if desc := tool.Get("description"); desc.Exists() {
					_ = declDoc.Set("description", desc.String())
				}
				if params := firstNonNullPath(tool, []string{"parameters", "parametersJsonSchema", "parameters_json_schema"}); params.Exists() {
					_ = declDoc.SetRaw("parametersJsonSchema", params.Raw)
					normalizeGeminiFunctionParametersJSONSchemaDoc(declDoc, "parametersJsonSchema")
				}
				entryDoc := ojson.NewDocString(`{"functionDeclarations":[]}`)
				translatorcommon.SetRawArrayItemsDoc(entryDoc, "functionDeclarations", [][]byte{declDoc.Bytes()})
				normalizedItems = append(normalizedItems, entryDoc.Bytes())
			} else {
				itemDoc := ojson.NewDocString(tool.Raw)
				if toolType == "" {
					normalizeSnakeCaseGeminiBuiltinKeysDoc(itemDoc, tool)
				}
				normalizedItems = append(normalizedItems, itemDoc.Bytes())
			}
		}
		return true
	})
	if len(normalizedItems) == 0 {
		_ = outDoc.SetRaw("tools", tools.Raw)
		return
	}
	translatorcommon.SetRawArrayItemsDoc(outDoc, "tools", normalizedItems)
}

type geminiInteractionsInputContext struct {
	items            [][]byte
	inModelTurn      bool
	lastStepType     string
	pendingSignature string
	// run follows the consecutive user content so that an attachment Gemini cannot
	// carry is refused only when its whole user turn is left with nothing to send.
	run translatorcommon.UserRun
	// instruction is set while the step being added is developer or system content.
	instruction bool
}

// userRun returns the tracker for content added with role. Model content and
// developer or system content close the open user turn and have no tracker, so
// they can never keep an emptied user turn alive.
func (ctx *geminiInteractionsInputContext) userRun(role string) *translatorcommon.UserRun {
	if role == "user" && !ctx.instruction {
		return &ctx.run
	}
	ctx.run.End()
	return nil
}

// appendText adds a text content; blank text does not keep a user turn alive.
func (ctx *geminiInteractionsInputContext) appendText(role, text string) {
	appendGeminiTextContent(&ctx.items, role, text)
	run := ctx.userRun(role)
	if strings.TrimSpace(text) != "" {
		run.Add()
	}
}

func appendInteractionsInput(items *[][]byte, input ojson.Result) error {
	if !input.Exists() {
		return nil
	}
	ctx := &geminiInteractionsInputContext{
		items: *items,
	}
	if input.Type == ojson.String {
		appendGeminiTextContent(&ctx.items, "user", input.String())
		ctx.lastStepType = "text"
		*items = ctx.items
		return nil
	}
	if input.IsArray() {
		input.ForEach(func(_, item ojson.Result) bool {
			appendInteractionsStepToGemini(ctx, item, "user")
			return true
		})
	} else if steps := input.Get("steps"); steps.Exists() && steps.IsArray() {
		defaultRole := "user"
		if role := input.Get("role").String(); role == "model" || role == "assistant" {
			defaultRole = "model"
		}
		ctx.instruction = translatorcommon.IsInteractionsInstructionStep(input, false)
		steps.ForEach(func(_, step ojson.Result) bool {
			appendInteractionsStepToGemini(ctx, step, defaultRole)
			return true
		})
		ctx.instruction = false
	} else {
		appendInteractionsStepToGemini(ctx, input, "user")
	}
	flushPendingGeminiSignature(ctx)
	*items = ctx.items
	ctx.run.End()
	return ctx.run.Err()
}

func appendInteractionsStepToGemini(ctx *geminiInteractionsInputContext, item ojson.Result, defaultRole string) {
	inheritedInstruction := ctx.instruction
	ctx.instruction = translatorcommon.IsInteractionsInstructionStep(item, inheritedInstruction)
	defer func() { ctx.instruction = inheritedInstruction }()
	if item.Type == ojson.String {
		if ctx.inModelTurn {
			flushPendingGeminiSignature(ctx)
			ctx.inModelTurn = false
		}
		ctx.appendText(defaultRole, item.String())
		ctx.lastStepType = "text"
		return
	}
	if steps := item.Get("steps"); steps.Exists() && steps.IsArray() {
		role := defaultRole
		if itemRole := item.Get("role").String(); itemRole == "model" || itemRole == "assistant" {
			role = "model"
		} else if itemRole == "user" {
			role = "user"
		}
		steps.ForEach(func(_, child ojson.Result) bool {
			appendInteractionsStepToGemini(ctx, child, role)
			return true
		})
		return
	}
	stepType := item.Get("type").String()
	switch stepType {
	case "model_output":
		ctx.run.End()
		if ctx.pendingSignature != "" {
			carrier := geminiTextPartJSON("", false)
			carrier, _ = ojson.SetBytes(carrier, "thoughtSignature", ctx.pendingSignature)
			ctx.pendingSignature = ""
			if ctx.inModelTurn && len(ctx.items) > 0 && ojson.GetBytesNoCopy(ctx.items[len(ctx.items)-1], "role").String() == "model" {
				ctx.items[len(ctx.items)-1] = appendGeminiContentPart(ctx.items[len(ctx.items)-1], carrier)
			} else {
				ctx.items = append(ctx.items, interactionsGeminiContent("model", [][]byte{carrier}))
			}
		}
		partItems := extractInteractionsStepContentPartsToGemini(item, false)
		if len(partItems) > 0 {
			if ctx.inModelTurn && len(ctx.items) > 0 && ojson.GetBytesNoCopy(ctx.items[len(ctx.items)-1], "role").String() == "model" {
				ctx.items[len(ctx.items)-1] = appendGeminiContentParts(ctx.items[len(ctx.items)-1], partItems)
			} else {
				ctx.items = append(ctx.items, interactionsGeminiContent("model", partItems))
			}
		}
		ctx.inModelTurn = true
		ctx.lastStepType = "model_output"
	case "thought":
		ctx.run.End()
		if sig := firstNonEmptyString(item.Get("signature").String(), item.Get("thought_signature").String(), item.Get("thoughtSignature").String()); sig != "" {
			if ctx.pendingSignature != "" && ctx.pendingSignature != sig {
				carrier := geminiTextPartJSON("", false)
				carrier, _ = ojson.SetBytes(carrier, "thoughtSignature", ctx.pendingSignature)
				if ctx.inModelTurn && len(ctx.items) > 0 && ojson.GetBytesNoCopy(ctx.items[len(ctx.items)-1], "role").String() == "model" {
					ctx.items[len(ctx.items)-1] = appendGeminiContentPart(ctx.items[len(ctx.items)-1], carrier)
				} else {
					ctx.items = append(ctx.items, interactionsGeminiContent("model", [][]byte{carrier}))
				}
			}
			ctx.pendingSignature = sig
		}
		partItems := extractInteractionsThoughtPartsToGemini(item)
		if len(partItems) > 0 {
			if ctx.inModelTurn && len(ctx.items) > 0 && ojson.GetBytesNoCopy(ctx.items[len(ctx.items)-1], "role").String() == "model" {
				ctx.items[len(ctx.items)-1] = appendGeminiContentParts(ctx.items[len(ctx.items)-1], partItems)
			} else {
				ctx.items = append(ctx.items, interactionsGeminiContent("model", partItems))
			}
		}
		ctx.inModelTurn = true
		ctx.lastStepType = "thought"
	case "function_call":
		ctx.run.End()
		sig := firstNonEmptyString(item.Get("signature").String(), item.Get("thought_signature").String(), item.Get("thoughtSignature").String())
		if sig == "" && ctx.pendingSignature != "" {
			sig = ctx.pendingSignature
			ctx.pendingSignature = ""
		} else if sig != "" && ctx.pendingSignature != "" {
			if ctx.pendingSignature == sig {
				ctx.pendingSignature = ""
			} else {
				carrier := geminiTextPartJSON("", false)
				carrier, _ = ojson.SetBytes(carrier, "thoughtSignature", ctx.pendingSignature)
				ctx.pendingSignature = ""
				if ctx.inModelTurn && len(ctx.items) > 0 && ojson.GetBytesNoCopy(ctx.items[len(ctx.items)-1], "role").String() == "model" {
					ctx.items[len(ctx.items)-1] = appendGeminiContentPart(ctx.items[len(ctx.items)-1], carrier)
				} else {
					ctx.items = append(ctx.items, interactionsGeminiContent("model", [][]byte{carrier}))
				}
			}
		}
		part := buildGeminiFunctionCallPartWithSig(item, sig)
		if ctx.inModelTurn && len(ctx.items) > 0 && ojson.GetBytesNoCopy(ctx.items[len(ctx.items)-1], "role").String() == "model" {
			ctx.items[len(ctx.items)-1] = appendGeminiContentPart(ctx.items[len(ctx.items)-1], part)
		} else {
			ctx.items = append(ctx.items, interactionsGeminiContent("model", [][]byte{part}))
		}
		ctx.inModelTurn = true
		ctx.lastStepType = "function_call"
	case "function_result":
		if ctx.inModelTurn {
			flushPendingGeminiSignature(ctx)
			ctx.inModelTurn = false
		}
		part := buildGeminiFunctionResultPart(item)
		// A tool result is content the model reads, so it keeps the surrounding user turn.
		ctx.run.Add()
		if ctx.lastStepType == "function_result" && len(ctx.items) > 0 && ojson.GetBytesNoCopy(ctx.items[len(ctx.items)-1], "role").String() == "user" {
			ctx.items[len(ctx.items)-1] = appendGeminiUserContentPart(ctx.items[len(ctx.items)-1], part)
		} else {
			ctx.items = append(ctx.items, interactionsGeminiContent("user", [][]byte{part}))
		}
		ctx.lastStepType = "function_result"
	case "user_input", "":
		if ctx.inModelTurn {
			flushPendingGeminiSignature(ctx)
			ctx.inModelTurn = false
		}
		if item.Get("parts").Exists() {
			appendInteractionsNativeContent(ctx, item, defaultRole)
		} else {
			appendInteractionsContentList(ctx, defaultRole, item.Get("content"))
		}
		ctx.lastStepType = "user_input"
	default:
		if ctx.inModelTurn {
			flushPendingGeminiSignature(ctx)
			ctx.inModelTurn = false
		}
		if item.Get("parts").Exists() {
			appendInteractionsNativeContent(ctx, item, defaultRole)
		} else if item.Get("content").Exists() {
			appendInteractionsContentList(ctx, defaultRole, item.Get("content"))
		} else if text := item.Get("text"); text.Exists() {
			ctx.appendText(defaultRole, text.String())
		}
		ctx.lastStepType = "default"
	}
}

func flushPendingGeminiSignature(ctx *geminiInteractionsInputContext) {
	if ctx.pendingSignature == "" {
		return
	}
	carrier := geminiTextPartJSON("", false)
	carrier, _ = ojson.SetBytes(carrier, "thoughtSignature", ctx.pendingSignature)
	ctx.pendingSignature = ""
	if len(ctx.items) > 0 && ojson.GetBytesNoCopy(ctx.items[len(ctx.items)-1], "role").String() == "model" {
		ctx.items[len(ctx.items)-1] = appendGeminiContentPart(ctx.items[len(ctx.items)-1], carrier)
	} else {
		ctx.items = append(ctx.items, interactionsGeminiContent("model", [][]byte{carrier}))
	}
}

func appendGeminiContentPart(content []byte, part []byte) []byte {
	parts := ojson.GetBytesNoCopy(content, "parts").Array()
	rawParts := make([][]byte, 0, len(parts)+1)
	for _, p := range parts {
		rawParts = append(rawParts, []byte(p.Raw))
	}
	rawParts = append(rawParts, part)
	updated, err := ojson.SetRawBytes(content, "parts", translatorcommon.JoinRawArray(rawParts))
	if err != nil {
		return content
	}
	return updated
}

func appendGeminiContentParts(content []byte, newParts [][]byte) []byte {
	if len(newParts) == 0 {
		return content
	}
	parts := ojson.GetBytesNoCopy(content, "parts").Array()
	rawParts := make([][]byte, 0, len(parts)+len(newParts))
	for _, p := range parts {
		rawParts = append(rawParts, []byte(p.Raw))
	}
	rawParts = append(rawParts, newParts...)
	updated, err := ojson.SetRawBytes(content, "parts", translatorcommon.JoinRawArray(rawParts))
	if err != nil {
		return content
	}
	return updated
}

func appendGeminiUserContentPart(content []byte, part []byte) []byte {
	parts := ojson.GetBytesNoCopy(content, "parts").Array()
	rawParts := make([][]byte, 0, len(parts)+1)
	for _, p := range parts {
		rawParts = append(rawParts, []byte(p.Raw))
	}
	rawParts = append(rawParts, part)
	rawParts = translatorcommon.ReorderGeminiUserParts(rawParts)
	updated, err := ojson.SetRawBytes(content, "parts", translatorcommon.JoinRawArray(rawParts))
	if err != nil {
		return content
	}
	return updated
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func extractInteractionsThoughtPartDocsToGemini(step ojson.Result) []*ojson.Doc {
	for _, field := range []string{"content", "summary", "text"} {
		content := step.Get(field)
		if !content.Exists() {
			continue
		}
		if partDocs := interactionsContentToGeminiPartDocs(content, true); len(partDocs) > 0 {
			return partDocs
		}
	}
	return nil
}

func extractInteractionsThoughtPartsToGemini(step ojson.Result) [][]byte {
	partDocs := extractInteractionsThoughtPartDocsToGemini(step)
	if len(partDocs) == 0 {
		return nil
	}
	partItems := make([][]byte, 0, len(partDocs))
	for _, partDoc := range partDocs {
		partItems = append(partItems, partDoc.Bytes())
	}
	return partItems
}

func extractInteractionsStepContentPartsToGemini(step ojson.Result, thought bool) [][]byte {
	content := step.Get("content")
	if !content.Exists() {
		content = step.Get("text")
	}
	if !content.Exists() {
		return nil
	}
	var partItems [][]byte
	if content.IsArray() {
		content.ForEach(func(_, part ojson.Result) bool {
			if partJSON := interactionsContentPartToGeminiPart(part, thought); len(partJSON) > 0 {
				partItems = append(partItems, partJSON)
			}
			return true
		})
	} else if content.IsObject() {
		if partJSON := interactionsContentPartToGeminiPart(content, thought); len(partJSON) > 0 {
			partItems = append(partItems, partJSON)
		}
	} else if content.Type == ojson.String {
		partItems = append(partItems, geminiTextPartJSON(content.String(), thought))
	}
	return partItems
}

func buildGeminiFunctionCallPart(item ojson.Result) []byte {
	return buildGeminiFunctionCallPartWithSig(item, "")
}

func buildGeminiFunctionCallPartWithSig(item ojson.Result, sig string) []byte {
	partDoc := ojson.NewDocString(`{"functionCall":{"name":"","args":{}}}`)
	_ = partDoc.Set("functionCall.name", item.Get("name").String())
	if callID := item.Get("call_id"); callID.Exists() {
		_ = partDoc.Set("functionCall.id", callID.String())
	} else if id := item.Get("id"); id.Exists() {
		_ = partDoc.Set("functionCall.id", id.String())
	}
	translatorcommon.SetGeminiFunctionCallArgsDoc(partDoc, "functionCall.args", item.Get("arguments"))
	if sig != "" {
		_ = partDoc.Set("thoughtSignature", sig)
	}
	return partDoc.Bytes()
}

func buildGeminiFunctionResultPart(item ojson.Result) []byte {
	partDoc := ojson.NewDocString(`{"functionResponse":{"name":"","response":{}}}`)
	_ = partDoc.Set("functionResponse.name", item.Get("name").String())
	if callID := item.Get("call_id"); callID.Exists() {
		_ = partDoc.Set("functionResponse.id", callID.String())
	} else if id := item.Get("id"); id.Exists() {
		_ = partDoc.Set("functionResponse.id", id.String())
	}
	setGeminiFunctionResultContentDoc(partDoc, item.Get("result"))
	return partDoc.Bytes()
}

func geminiInteractionsStringField(obj ojson.Result, path string) string {
	if value := obj.Get(path); value.Type == ojson.String {
		return value.String()
	}
	return ""
}

func geminiInteractionsHasOnlyKey(obj ojson.Result, target string) bool {
	if !obj.IsObject() {
		return false
	}
	found := false
	only := true
	obj.ForEach(func(key, _ ojson.Result) bool {
		if key.String() != target {
			only = false
			return false
		}
		found = true
		return true
	})
	return found && only
}

func isGeminiInteractionsMediaObject(item ojson.Result) bool {
	if !item.IsObject() {
		return false
	}
	if geminiInteractionsHasOnlyKey(item, "inline_data") || geminiInteractionsHasOnlyKey(item, "inlineData") {
		return true
	}
	itemType := strings.ToLower(strings.TrimSpace(geminiInteractionsStringField(item, "type")))
	valid := true
	switch itemType {
	case "image":
		item.ForEach(func(key, _ ojson.Result) bool {
			switch key.String() {
			case "type", "data", "mime_type", "mimeType", "url", "uri", "resolution", "display_name", "displayName":
				return true
			default:
				valid = false
				return false
			}
		})
		return valid
	case "audio":
		item.ForEach(func(key, _ ojson.Result) bool {
			switch key.String() {
			case "type", "data", "mime_type", "mimeType", "url", "uri", "sample_rate", "sampleRate", "channels", "rate", "display_name", "displayName":
				return true
			default:
				valid = false
				return false
			}
		})
		return valid
	case "video":
		item.ForEach(func(key, _ ojson.Result) bool {
			switch key.String() {
			case "type", "data", "mime_type", "mimeType", "url", "uri", "resolution", "fps", "display_name", "displayName":
				return true
			default:
				valid = false
				return false
			}
		})
		return valid
	case "document":
		item.ForEach(func(key, _ ojson.Result) bool {
			switch key.String() {
			case "type", "data", "mime_type", "mimeType", "url", "uri", "display_name", "displayName":
				return true
			default:
				valid = false
				return false
			}
		})
		return valid
	case "image_url", "input_audio", "file":
		item.ForEach(func(key, _ ojson.Result) bool {
			switch key.String() {
			case "type", itemType:
				return true
			default:
				valid = false
				return false
			}
		})
		return valid
	default:
		return false
	}
}

func geminiInlineDataPartFromFields(mimeType, data string) []byte {
	if mimeType == "" || data == "" {
		return nil
	}
	partDoc := ojson.NewDocString(`{"inlineData":{"mimeType":"","data":""}}`)
	_ = partDoc.Set("inlineData.mimeType", mimeType)
	_ = partDoc.Set("inlineData.data", data)
	return partDoc.Bytes()
}

func geminiInlineDataPartFromDataURLFields(dataURL string) []byte {
	if mimeType, data, ok := translatorcommon.NormalizeOpenAIFileData("", "", dataURL); ok {
		return geminiInlineDataPartFromFields(mimeType, data)
	}
	return nil
}

func geminiInteractionsFunctionResultInlineMedia(item ojson.Result) []byte {
	if !isGeminiInteractionsMediaObject(item) {
		return nil
	}
	for _, key := range [2]string{"inline_data", "inlineData"} {
		if geminiInteractionsHasOnlyKey(item, key) {
			if inline := item.Get(key); inline.IsObject() {
				if data := geminiInteractionsStringField(inline, "data"); data != "" {
					mimeType := firstNonEmptyString(
						geminiInteractionsStringField(inline, "mimeType"),
						geminiInteractionsStringField(inline, "mime_type"),
					)
					return geminiInlineDataPartFromFields(mimeType, data)
				}
			}
			return nil
		}
	}
	switch strings.ToLower(strings.TrimSpace(geminiInteractionsStringField(item, "type"))) {
	case "image", "audio", "video", "document":
		mimeType := firstNonEmptyString(
			geminiInteractionsStringField(item, "mime_type"),
			geminiInteractionsStringField(item, "mimeType"),
		)
		if data := geminiInteractionsStringField(item, "data"); data != "" {
			if trimmed := strings.TrimSpace(data); len(trimmed) >= 5 && strings.EqualFold(trimmed[:5], "data:") {
				parsedMime, parsedData, ok := translatorcommon.NormalizeOpenAIFileData("", "", trimmed)
				if !ok {
					return nil
				}
				if mimeType == "" {
					mimeType = parsedMime
				}
				return geminiInlineDataPartFromFields(mimeType, parsedData)
			}
			return geminiInlineDataPartFromFields(mimeType, data)
		}
		if dataURL := firstNonEmptyString(
			geminiInteractionsStringField(item, "url"),
			geminiInteractionsStringField(item, "uri"),
		); dataURL != "" {
			return geminiInlineDataPartFromDataURLFields(dataURL)
		}
	case "image_url":
		return geminiInlineDataPartFromDataURLFields(geminiInteractionsStringField(item, "image_url.url"))
	case "input_audio":
		if data := geminiInteractionsStringField(item, "input_audio.data"); data != "" {
			mimeType := interactionsInputAudioMimeType(geminiInteractionsStringField(item, "input_audio.format"))
			return geminiInlineDataPartFromFields(mimeType, data)
		}
	case "file":
		filename := geminiInteractionsStringField(item, "file.filename")
		fileData := geminiInteractionsStringField(item, "file.file_data")
		if mimeType, data, ok := translatorcommon.NormalizeOpenAIFileData(filename, "", fileData); ok {
			return geminiInlineDataPartFromFields(mimeType, data)
		}
	}
	return nil
}

func setGeminiFunctionResultContentDoc(partDoc *ojson.Doc, result ojson.Result) {
	if result.IsObject() {
		if mediaPart := geminiInteractionsFunctionResultInlineMedia(result); len(mediaPart) > 0 {
			_ = partDoc.Set("functionResponse.response.result", "")
			_ = partDoc.SetRawBytes("functionResponse.parts", translatorcommon.JoinRawArray([][]byte{mediaPart}))
			return
		}
		translatorcommon.SetGeminiFunctionResponseResultDoc(partDoc, "functionResponse.response", result)
		return
	}
	if !result.IsArray() {
		translatorcommon.SetGeminiFunctionResponseResultDoc(partDoc, "functionResponse.response", result)
		return
	}

	var mediaParts [][]byte
	var textParts []string
	var rawParts [][]byte
	allText := true
	result.ForEach(func(_, item ojson.Result) bool {
		if mediaPart := geminiInteractionsFunctionResultInlineMedia(item); len(mediaPart) > 0 {
			mediaParts = append(mediaParts, mediaPart)
			return true
		}
		if item.IsObject() && strings.EqualFold(strings.TrimSpace(geminiInteractionsStringField(item, "type")), "text") {
			if textRes := item.Get("text"); textRes.Type == ojson.String {
				textParts = append(textParts, textRes.String())
			} else {
				allText = false
			}
		} else {
			allText = false
		}
		rawParts = append(rawParts, []byte(item.Raw))
		return true
	})

	if len(mediaParts) == 0 {
		translatorcommon.SetGeminiFunctionResponseResultDoc(partDoc, "functionResponse.response", result)
		return
	}

	switch {
	case len(rawParts) == 0:
		_ = partDoc.Set("functionResponse.response.result", "")
	case allText:
		_ = partDoc.Set("functionResponse.response.result", strings.Join(textParts, "\n"))
	case len(rawParts) == 1:
		translatorcommon.SetGeminiFunctionResponseRawDoc(partDoc, "functionResponse.response", string(rawParts[0]))
	default:
		translatorcommon.SetGeminiFunctionResponseRawDoc(partDoc, "functionResponse.response", string(translatorcommon.JoinRawArray(rawParts)))
	}
	_ = partDoc.SetRawBytes("functionResponse.parts", translatorcommon.JoinRawArray(mediaParts))
}

func appendInteractionsNativeContent(ctx *geminiInteractionsInputContext, item ojson.Result, defaultRole string) {
	parts := item.Get("parts")
	if !parts.Exists() || !parts.IsArray() {
		return
	}
	role := interactionsGeminiContentRole(item.Get("role").String(), defaultRole)
	run := ctx.userRun(role)
	partItems := make([][]byte, 0, 4)
	parts.ForEach(func(_, part ojson.Result) bool {
		partJSON := interactionsNativeGeminiPart(part)
		if len(partJSON) == 0 {
			if droppedType := translatorcommon.InteractionsAttachmentType(part); droppedType != "" {
				run.Drop(droppedType)
			}
			return true
		}
		partItems = append(partItems, partJSON)
		if translatorcommon.GeminiPartIsSendable(partJSON) {
			run.Add()
		}
		return true
	})
	if len(partItems) == 0 {
		return
	}
	ctx.items = append(ctx.items, interactionsGeminiContent(role, partItems))
}

func interactionsGeminiContentRole(role, defaultRole string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "model", "assistant":
		return "model"
	case "user":
		return "user"
	}
	if defaultRole == "model" {
		return "model"
	}
	return "user"
}

func interactionsNativeGeminiPart(part ojson.Result) []byte {
	switch {
	case part.Get("functionCall").IsObject():
		return translatorcommon.NormalizeGeminiFunctionCallPart(part)
	case part.Get("functionResponse").IsObject():
		return translatorcommon.NormalizeGeminiFunctionResponsePart(part)
	case part.Get("text").Exists(), part.Get("functionCall").Exists(), part.Get("functionResponse").Exists():
		return []byte(part.Raw)
	case part.Get("inlineData").Exists():
		return geminiInlineDataPartJSON(part.Get("inlineData"))
	case part.Get("fileData").Exists():
		return geminiFileDataPartJSON(part.Get("fileData"))
	case part.Get("inline_data").Exists():
		return geminiInlineDataPartJSON(part.Get("inline_data"))
	case part.Get("file_data").Exists():
		return geminiFileDataPartJSON(part.Get("file_data"))
	}
	return nil
}

// appendInteractionsContentPart adds one content part. run is nil for model
// content; for user content it records what is sent and what cannot be.
func appendInteractionsContentPart(items *[][]byte, role string, part ojson.Result, run *translatorcommon.UserRun) {
	partJSON := interactionsContentPartToGeminiPart(part, false)
	if len(partJSON) == 0 {
		if droppedType := translatorcommon.InteractionsAttachmentType(part); droppedType != "" {
			run.Drop(droppedType)
		}
		return
	}
	*items = append(*items, interactionsGeminiContent(role, [][]byte{partJSON}))
	if translatorcommon.GeminiPartIsSendable(partJSON) {
		run.Add()
	}
}

func interactionsContentPartToGeminiPart(part ojson.Result, thought bool) []byte {
	partDoc := interactionsContentPartToGeminiPartDoc(part, thought)
	if partDoc == nil {
		return nil
	}
	return partDoc.Bytes()
}

func interactionsContentPartToGeminiPartDoc(part ojson.Result, thought bool) *ojson.Doc {
	if text := part.Get("text"); text.Exists() {
		return geminiTextPartDoc(text.String(), thought)
	}
	var partDoc *ojson.Doc
	if inline := part.Get("inline_data"); inline.Exists() {
		partDoc = geminiInlineDataPartDoc(inline)
	} else if inline := part.Get("inlineData"); inline.Exists() {
		partDoc = geminiInlineDataPartDoc(inline)
	} else {
		partType := strings.ToLower(strings.TrimSpace(part.Get("type").String()))
		switch partType {
		case "text":
			if text := part.Get("text"); text.Exists() {
				return geminiTextPartDoc(text.String(), thought)
			}
		case "image", "audio", "video", "document":
			if mime := part.Get("mime_type"); mime.Exists() || part.Get("mimeType").Exists() {
				mimeType := mime.String()
				if mimeType == "" {
					mimeType = part.Get("mimeType").String()
				}
				data := part.Get("data").String()
				if data != "" {
					partDoc = geminiInlineDataPartDoc(ojson.Parse(fmt.Sprintf(`{"mime_type":%q,"data":%q}`, mimeType, data)))
				}
			}
			// uri is the Interactions spelling of file_uri.
			if partDoc == nil {
				if fileURI := firstNonEmptyString(part.Get("file_uri").String(), part.Get("fileUri").String(), part.Get("uri").String()); fileURI != "" {
					mimeType := part.Get("mime_type").String()
					if mimeType == "" {
						mimeType = part.Get("mimeType").String()
					}
					partDoc = geminiFileDataPartDoc(ojson.Parse(fmt.Sprintf(`{"mimeType":%q,"fileUri":%q}`, mimeType, fileURI)))
				}
			}
			if partDoc == nil {
				if url := part.Get("url"); url.Exists() {
					partDoc = geminiInlineDataPartFromDataURLDoc(url.String())
				}
			}
		case "image_url":
			partDoc = geminiInlineDataPartFromDataURLDoc(part.Get("image_url.url").String())
		case "input_audio":
			mimeType := interactionsInputAudioMimeType(part.Get("input_audio.format").String())
			partDoc = geminiInlineDataPartDoc(ojson.Parse(fmt.Sprintf(`{"mime_type":%q,"data":%q}`, mimeType, part.Get("input_audio.data").String())))
		case "file":
			filename := part.Get("file.filename").String()
			fileData := part.Get("file.file_data").String()
			if mimeType, data, ok := translatorcommon.NormalizeOpenAIFileData(filename, "", fileData); ok {
				partDoc = geminiInlineDataPartDoc(ojson.Parse(fmt.Sprintf(`{"mime_type":%q,"data":%q}`, mimeType, data)))
			}
		}
	}
	if partDoc == nil {
		return nil
	}
	if thought {
		_ = partDoc.Set("thought", true)
	}
	return partDoc
}

func geminiTextPartDoc(text string, thought bool) *ojson.Doc {
	partDoc := ojson.NewDocString(`{"text":""}`)
	_ = partDoc.Set("text", text)
	if thought {
		_ = partDoc.Set("thought", true)
	}
	return partDoc
}

func geminiTextPartJSON(text string, thought bool) []byte {
	return geminiTextPartDoc(text, thought).Bytes()
}

func geminiInlineDataPartDoc(inline ojson.Result) *ojson.Doc {
	mimeType := inline.Get("mimeType").String()
	if mimeType == "" {
		mimeType = inline.Get("mime_type").String()
	}
	data := inline.Get("data").String()
	if mimeType == "" || data == "" {
		return nil
	}
	partDoc := ojson.NewDocString(`{"inlineData":{"mimeType":"","data":""}}`)
	_ = partDoc.Set("inlineData.mimeType", mimeType)
	_ = partDoc.Set("inlineData.data", data)
	return partDoc
}

func geminiInlineDataPartJSON(inline ojson.Result) []byte {
	partDoc := geminiInlineDataPartDoc(inline)
	if partDoc == nil {
		return nil
	}
	return partDoc.Bytes()
}

func geminiFileDataPartDoc(fileData ojson.Result) *ojson.Doc {
	mimeType := fileData.Get("mimeType").String()
	if mimeType == "" {
		mimeType = fileData.Get("mime_type").String()
	}
	fileURI := fileData.Get("fileUri").String()
	if fileURI == "" {
		fileURI = fileData.Get("file_uri").String()
	}
	if mimeType == "" || fileURI == "" {
		return nil
	}
	partDoc := ojson.NewDocString(`{"fileData":{"mimeType":"","fileUri":""}}`)
	_ = partDoc.Set("fileData.mimeType", mimeType)
	_ = partDoc.Set("fileData.fileUri", fileURI)
	return partDoc
}

func geminiFileDataPartJSON(fileData ojson.Result) []byte {
	partDoc := geminiFileDataPartDoc(fileData)
	if partDoc == nil {
		return nil
	}
	return partDoc.Bytes()
}

func geminiInlineDataPartFromDataURLDoc(dataURL string) *ojson.Doc {
	if !strings.HasPrefix(dataURL, "data:") {
		return nil
	}
	payload := dataURL[5:]
	pieces := strings.SplitN(payload, ";", 2)
	if len(pieces) != 2 || !strings.HasPrefix(pieces[1], "base64,") {
		return nil
	}
	mimeType := pieces[0]
	data := pieces[1][7:]
	return geminiInlineDataPartDoc(ojson.Parse(fmt.Sprintf(`{"mime_type":%q,"data":%q}`, mimeType, data)))
}

func geminiInlineDataPartFromDataURL(dataURL string) []byte {
	partDoc := geminiInlineDataPartFromDataURLDoc(dataURL)
	if partDoc == nil {
		return nil
	}
	return partDoc.Bytes()
}

func interactionsInputAudioMimeType(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "wav":
		return "audio/wav"
	case "mp3":
		return "audio/mpeg"
	case "flac":
		return "audio/flac"
	case "opus":
		return "audio/opus"
	case "pcm16":
		return "audio/pcm"
	default:
		return "audio/mpeg"
	}
}

func geminiInlineDataToInteractionsContent(mimeType, data string) []byte {
	itemDoc := ojson.NewDocString(`{"type":"","mime_type":"","data":""}`)
	_ = itemDoc.Set("type", geminiInteractionsMediaType(mimeType))
	_ = itemDoc.Set("mime_type", mimeType)
	_ = itemDoc.Set("data", data)
	return itemDoc.Bytes()
}

// geminiFileDataToInteractionsContent maps a Gemini fileData part onto an
// Interactions media part that references the file by uri. It returns nil when
// the part names no uri, which leaves nothing to send.
func geminiFileDataToInteractionsContent(fileData ojson.Result) []byte {
	fileURI := strings.TrimSpace(fileData.Get("fileUri").String())
	if fileURI == "" {
		fileURI = strings.TrimSpace(fileData.Get("file_uri").String())
	}
	if fileURI == "" {
		return nil
	}
	mimeType := fileData.Get("mimeType").String()
	if mimeType == "" {
		mimeType = fileData.Get("mime_type").String()
	}
	itemDoc := ojson.NewDocString(`{"type":"","uri":""}`)
	_ = itemDoc.Set("type", geminiInteractionsMediaType(mimeType))
	_ = itemDoc.Set("uri", fileURI)
	if mimeType != "" {
		_ = itemDoc.Set("mime_type", mimeType)
	}
	return itemDoc.Bytes()
}

// geminiInteractionsMediaType picks the Interactions content type for a MIME type.
func geminiInteractionsMediaType(mimeType string) string {
	lower := strings.ToLower(mimeType)
	switch {
	case strings.HasPrefix(lower, "image/"):
		return "image"
	case strings.HasPrefix(lower, "audio/"):
		return "audio"
	case strings.HasPrefix(lower, "video/"):
		return "video"
	}
	return "document"
}

func appendInteractionsContentList(ctx *geminiInteractionsInputContext, role string, content ojson.Result) {
	if !content.Exists() {
		return
	}
	run := ctx.userRun(role)
	if content.IsArray() {
		content.ForEach(func(_, part ojson.Result) bool {
			appendInteractionsContentPart(&ctx.items, role, part, run)
			return true
		})
		return
	}
	if content.IsObject() {
		appendInteractionsContentPart(&ctx.items, role, content, run)
	} else if content.Type == ojson.String {
		ctx.appendText(role, content.String())
	}
}

func appendInteractionsStepContent(items *[][]byte, role string, item ojson.Result, thought bool) {
	content := item.Get("content")
	if !content.Exists() {
		return
	}
	partItems := make([][]byte, 0, 4)
	if content.IsArray() {
		content.ForEach(func(_, part ojson.Result) bool {
			if partJSON := interactionsContentPartToGeminiPart(part, thought); len(partJSON) > 0 {
				partItems = append(partItems, partJSON)
			}
			return true
		})
	} else if content.IsObject() {
		if partJSON := interactionsContentPartToGeminiPart(content, thought); len(partJSON) > 0 {
			partItems = append(partItems, partJSON)
		}
	} else if content.Type == ojson.String {
		partItems = append(partItems, geminiTextPartJSON(content.String(), thought))
	}
	if len(partItems) > 0 {
		*items = append(*items, interactionsGeminiContent(role, partItems))
	}
}

func appendInteractionsFunctionCall(items *[][]byte, item ojson.Result) {
	part := buildGeminiFunctionCallPart(item)
	*items = append(*items, interactionsGeminiContent("model", [][]byte{part}))
}

func appendInteractionsFunctionResult(items *[][]byte, item ojson.Result) {
	part := buildGeminiFunctionResultPart(item)
	*items = append(*items, interactionsGeminiContent("user", [][]byte{part}))
}

func appendGeminiTextContent(items *[][]byte, role, text string) {
	*items = append(*items, interactionsGeminiContent(role, [][]byte{geminiTextPartJSON(text, false)}))
}

func interactionsGeminiContent(role string, parts [][]byte) []byte {
	contentDoc := ojson.NewDocString(`{"role":"","parts":[]}`)
	_ = contentDoc.Set("role", role)
	_ = contentDoc.SetRawBytes("parts", translatorcommon.JoinRawArray(parts))
	return contentDoc.Bytes()
}

func firstInteractionsGeminiUsage(usage ojson.Result, paths ...string) ojson.Result {
	for _, path := range paths {
		if value := usage.Get(path); value.Exists() {
			return value
		}
	}
	return ojson.Result{}
}

func setInteractionsUsageFromGeminiDoc(outDoc *ojson.Doc, path string, root ojson.Result) {
	usage := root.Get("usageMetadata")
	if !usage.Exists() {
		usage = root.Get("usage_metadata")
	}
	if !usage.Exists() {
		usage = root.Get("cpaUsageMetadata")
	}
	if !usage.Exists() {
		return
	}
	_ = outDoc.Set(path+".input_tokens", firstInteractionsGeminiUsage(usage, "promptTokenCount", "prompt_token_count").Int())
	_ = outDoc.Set(path+".output_tokens", firstInteractionsGeminiUsage(usage, "candidatesTokenCount", "candidates_token_count").Int())
	if reasoning := firstInteractionsGeminiUsage(usage, "thoughtsTokenCount", "thoughts_token_count"); reasoning.Exists() {
		_ = outDoc.Set(path+".reasoning_tokens", reasoning.Int())
	}
	_ = outDoc.Set(path+".total_tokens", firstInteractionsGeminiUsage(usage, "totalTokenCount", "total_token_count").Int())
	if cached := usage.Get("cachedContentTokenCount"); cached.Exists() {
		_ = outDoc.Set(path+".cached_tokens", cached.Int())
	} else if cached := usage.Get("cached_content_token_count"); cached.Exists() {
		_ = outDoc.Set(path+".cached_tokens", cached.Int())
	}
}

func setInteractionsStreamUsageFromGeminiDoc(outDoc *ojson.Doc, path string, root ojson.Result) {
	usage := root.Get("usageMetadata")
	if !usage.Exists() {
		usage = root.Get("usage_metadata")
	}
	if !usage.Exists() {
		usage = root.Get("cpaUsageMetadata")
	}
	if !usage.Exists() {
		return
	}
	inputTokens := firstInteractionsGeminiUsage(usage, "promptTokenCount", "prompt_token_count").Int()
	outputTokens := firstInteractionsGeminiUsage(usage, "candidatesTokenCount", "candidates_token_count").Int()
	totalTokens := firstInteractionsGeminiUsage(usage, "totalTokenCount", "total_token_count").Int()
	thoughtTokens := firstInteractionsGeminiUsage(usage, "thoughtsTokenCount", "thoughts_token_count").Int()
	cachedTokens := usage.Get("cachedContentTokenCount").Int()
	if cachedTokens == 0 {
		cachedTokens = usage.Get("cached_content_token_count").Int()
	}
	_ = outDoc.Set(path+".total_tokens", totalTokens)
	_ = outDoc.Set(path+".total_input_tokens", inputTokens)
	_ = outDoc.SetRaw(path+".input_tokens_by_modality", fmt.Sprintf(`[{"modality":"text","tokens":%d}]`, inputTokens))
	_ = outDoc.Set(path+".total_cached_tokens", cachedTokens)
	_ = outDoc.Set(path+".total_output_tokens", outputTokens)
	_ = outDoc.Set(path+".total_tool_use_tokens", 0)
	_ = outDoc.Set(path+".total_thought_tokens", thoughtTokens)
}

func appendInteractionsStepStart(out [][]byte, st *StreamState, stepType string, part ojson.Result) [][]byte {
	st.StepID = fmt.Sprintf("step_%d", time.Now().UnixNano())
	st.ActiveStepIndex = st.StepIndex
	st.StepIndex++
	st.ActiveStepType = stepType
	st.ActiveStepOpen = true
	stepStartDoc := ojson.NewDocString(`{"index":0,"step":{"type":""},"event_type":"step.start"}`)
	_ = stepStartDoc.Set("index", st.ActiveStepIndex)
	_ = stepStartDoc.Set("step.type", stepType)
	if stepType == "function_call" {
		st.HasFunctionCall = true
		id := interactionsFunctionPartID(part)
		if id == "" {
			id = st.StepID
		}
		_ = stepStartDoc.Set("step.id", id)
		_ = stepStartDoc.Set("step.name", part.Get("name").String())
		_ = stepStartDoc.SetRaw("step.arguments", `{}`)
	}
	return append(out, translatorcommon.SSEEventData("step.start", stepStartDoc.Bytes()))
}

func appendInteractionsStepStop(out [][]byte, st *StreamState) [][]byte {
	if !st.ActiveStepOpen {
		return out
	}
	stepStop := []byte(`{"index":0,"event_type":"step.stop"}`)
	stepStop, _ = ojson.SetBytes(stepStop, "index", st.ActiveStepIndex)
	out = append(out, translatorcommon.SSEEventData("step.stop", stepStop))
	st.ActiveStepOpen = false
	st.ActiveStepType = ""
	return out
}

func ensureInteractionsStep(out [][]byte, st *StreamState, stepType string, part ojson.Result) [][]byte {
	if st.ActiveStepOpen && st.ActiveStepType == stepType {
		return out
	}
	out = appendInteractionsStepStop(out, st)
	return appendInteractionsStepStart(out, st, stepType, part)
}

func appendGeminiPartToInteractionsStream(out [][]byte, st *StreamState, part ojson.Result) [][]byte {
	if text := part.Get("text"); text.Exists() && text.String() != "" {
		if part.Get("thought").Bool() {
			out = ensureInteractionsStep(out, st, "thought", ojson.Result{})
			deltaDoc := ojson.NewDocString(`{"index":0,"delta":{"content":{"text":"","type":"text"},"type":"thought_summary"},"event_type":"step.delta"}`)
			_ = deltaDoc.Set("index", st.ActiveStepIndex)
			_ = deltaDoc.Set("delta.content.text", text.String())
			out = append(out, translatorcommon.SSEEventData("step.delta", deltaDoc.Bytes()))
			return appendInteractionsThoughtSignature(out, st, part)
		}
		out = ensureInteractionsStep(out, st, "model_output", ojson.Result{})
		deltaDoc := ojson.NewDocString(`{"index":0,"delta":{"text":"","type":"text"},"event_type":"step.delta"}`)
		_ = deltaDoc.Set("index", st.ActiveStepIndex)
		_ = deltaDoc.Set("delta.text", text.String())
		out = append(out, translatorcommon.SSEEventData("step.delta", deltaDoc.Bytes()))
		return appendInteractionsThoughtSignature(out, st, part)
	}
	if fc := part.Get("functionCall"); fc.Exists() {
		out = appendInteractionsThoughtSignature(out, st, part)
		out = ensureInteractionsStep(out, st, "function_call", fc)
		deltaDoc := ojson.NewDocString(`{"index":0,"delta":{"arguments":"","type":"arguments_delta"},"event_type":"step.delta"}`)
		_ = deltaDoc.Set("index", st.ActiveStepIndex)
		arguments := `{}`
		if args := fc.Get("args"); args.Exists() {
			arguments = args.Raw
		}
		_ = deltaDoc.Set("delta.arguments", arguments)
		out = append(out, translatorcommon.SSEEventData("step.delta", deltaDoc.Bytes()))
		return appendInteractionsStepStop(out, st)
	}
	if fr := translatorcommon.GeminiPartFunctionResponse(part); fr.Exists() {
		out = ensureInteractionsStep(out, st, "function_result", fr)
		deltaDoc := ojson.NewDocString(`{"index":0,"delta":{"type":"function_result","name":"","result":{}},"event_type":"step.delta"}`)
		_ = deltaDoc.Set("index", st.ActiveStepIndex)
		_ = deltaDoc.Set("delta.name", fr.Get("name").String())
		setInteractionsResultFromGeminiFunctionResponse(deltaDoc, "delta.result", fr)
		out = append(out, translatorcommon.SSEEventData("step.delta", deltaDoc.Bytes()))
		return appendInteractionsStepStop(out, st)
	}
	if sig := interactionsThoughtSignature(part); sig != "" {
		return appendInteractionsThoughtSignature(out, st, part)
	}
	return out
}

func appendInteractionsThoughtSignature(out [][]byte, st *StreamState, part ojson.Result) [][]byte {
	if signature := interactionsThoughtSignature(part); signature != "" {
		out = ensureInteractionsStep(out, st, "thought", ojson.Result{})
		signatureDeltaDoc := ojson.NewDocString(`{"index":0,"delta":{"signature":"","type":"thought_signature"},"event_type":"step.delta"}`)
		_ = signatureDeltaDoc.Set("index", st.ActiveStepIndex)
		_ = signatureDeltaDoc.Set("delta.signature", signature)
		return append(out, translatorcommon.SSEEventData("step.delta", signatureDeltaDoc.Bytes()))
	}
	return out
}

func interactionsFunctionPartID(part ojson.Result) string {
	if id := part.Get("id"); id.Exists() {
		return id.String()
	}
	if callID := part.Get("call_id"); callID.Exists() {
		return callID.String()
	}
	return ""
}

func interactionsThoughtSignature(part ojson.Result) string {
	for _, path := range []string{"thoughtSignature", "thought_signature", "extra_content.google.thought_signature"} {
		if signature := strings.TrimSpace(part.Get(path).String()); signature != "" {
			return signature
		}
	}
	return ""
}

type geminiInteractionsToolRef struct {
	slot       int
	name       string
	explicitID string
}

type geminiInteractionsToolIDPlan struct {
	callIDs    []string
	resultIDs  []string
	callCursor int
	resCursor  int
}

func (p *geminiInteractionsToolIDPlan) nextCallID() string {
	if p == nil || p.callCursor >= len(p.callIDs) {
		return ""
	}
	id := p.callIDs[p.callCursor]
	p.callCursor++
	return id
}

func (p *geminiInteractionsToolIDPlan) nextResultCallID() string {
	if p == nil || p.resCursor >= len(p.resultIDs) {
		return ""
	}
	id := p.resultIDs[p.resCursor]
	p.resCursor++
	return id
}

func geminiToolPartExplicitID(obj ojson.Result) string {
	for _, key := range []string{"id", "call_id", "callId"} {
		if v := obj.Get(key); v.Type == ojson.String {
			if raw := v.String(); strings.TrimSpace(raw) != "" {
				return raw
			}
		}
	}
	return ""
}

// buildGeminiInteractionsToolIDPlan pre-computes deterministic, paired
// function_call.id and function_result.call_id values across Gemini contents.
// Matching is scoped per tool wave so explicit IDs take precedence over FIFO
// pairing, ID-less calls can inherit explicit result IDs, synthesized IDs never
// collide with explicit IDs anywhere in the request, and abandoned tool calls
// do not leak into subsequent waves.
func buildGeminiInteractionsToolIDPlan(contents ojson.Result) *geminiInteractionsToolIDPlan {
	if !contents.IsArray() {
		return nil
	}

	var totalCalls, totalResults int
	var usedIDs map[string]struct{}
	recordUsedID := func(id string) {
		if id == "" {
			return
		}
		if usedIDs == nil {
			usedIDs = make(map[string]struct{})
		}
		usedIDs[id] = struct{}{}
	}

	contents.ForEach(func(_, content ojson.Result) bool {
		content.Get("parts").ForEach(func(_, part ojson.Result) bool {
			if fc := translatorcommon.GeminiPartFunctionCall(part); fc.Exists() {
				totalCalls++
				recordUsedID(geminiToolPartExplicitID(fc))
				return true
			}
			if fr := translatorcommon.GeminiPartFunctionResponse(part); fr.Exists() {
				totalResults++
				recordUsedID(geminiToolPartExplicitID(fr))
			}
			return true
		})
		return true
	})
	if totalCalls == 0 && totalResults == 0 {
		return nil
	}

	plan := &geminiInteractionsToolIDPlan{
		callIDs:   make([]string, totalCalls),
		resultIDs: make([]string, totalResults),
	}

	nextSeq := 0
	allocID := func() string {
		for {
			nextSeq++
			candidate := fmt.Sprintf("call_%d", nextSeq)
			if _, exists := usedIDs[candidate]; !exists {
				recordUsedID(candidate)
				return candidate
			}
		}
	}

	var waveCalls []geminiInteractionsToolRef
	var waveResults []geminiInteractionsToolRef
	waveHasResults := false

	resolveWave := func() {
		if len(waveCalls) == 0 && len(waveResults) == 0 {
			waveHasResults = false
			return
		}
		callMatched := make([]bool, len(waveCalls))
		resMatched := make([]bool, len(waveResults))

		pair := func(ci, ri int) {
			c := waveCalls[ci]
			r := waveResults[ri]
			id := c.explicitID
			if id == "" {
				id = r.explicitID
			}
			if id == "" {
				id = allocID()
			}
			plan.callIDs[c.slot] = id
			plan.resultIDs[r.slot] = id
			callMatched[ci] = true
			resMatched[ri] = true
		}

		// Pass 1: exact explicit (id, name) match.
		for ci, c := range waveCalls {
			if callMatched[ci] || c.explicitID == "" || c.name == "" {
				continue
			}
			for ri, r := range waveResults {
				if !resMatched[ri] && r.explicitID == c.explicitID && r.name == c.name {
					pair(ci, ri)
					break
				}
			}
		}

		// Pass 2: exact explicit id match.
		for ci, c := range waveCalls {
			if callMatched[ci] || c.explicitID == "" {
				continue
			}
			for ri, r := range waveResults {
				if !resMatched[ri] && r.explicitID == c.explicitID {
					pair(ci, ri)
					break
				}
			}
		}

		// canPairIDLess preserves FIFO order while ensuring an (idless, idless) pair
		// is only consumed when enough name-compatible ID-less entries remain on both
		// sides to pair all remaining explicit IDs without stranding them.
		canPairIDLess := func(cName, rName string, namelessFallback bool) bool {
			var cExp, cIDLess, rExp, rIDLess int
			for ci, c := range waveCalls {
				if callMatched[ci] {
					continue
				}
				if namelessFallback {
					if rName != "" && c.name != "" {
						continue
					}
				} else if c.name != cName {
					continue
				}
				if c.explicitID != "" {
					cExp++
				} else {
					cIDLess++
				}
			}
			for ri, r := range waveResults {
				if resMatched[ri] {
					continue
				}
				if namelessFallback {
					if cName != "" && r.name != "" {
						continue
					}
				} else if r.name != rName {
					continue
				}
				if r.explicitID != "" {
					rExp++
				} else {
					rIDLess++
				}
			}
			return cIDLess > rExp && rIDLess > cExp
		}

		// Pass 3: FIFO match by function name without overwriting conflicting explicit IDs,
		// deferring (idless, idless) pairs whenever consuming one would strand an explicit ID
		// (e.g. calls=[missing,"A"] vs results=[missing,"B"]) while preserving FIFO order
		// when enough ID-less entries remain (e.g. calls=[missing,"A"] vs results=[missing,missing]).
		for ci, c := range waveCalls {
			if callMatched[ci] || c.name == "" {
				continue
			}
			for ri, r := range waveResults {
				if resMatched[ri] || r.name != c.name {
					continue
				}
				if c.explicitID != "" && r.explicitID != "" {
					continue
				}
				if c.explicitID == "" && r.explicitID == "" && !canPairIDLess(c.name, r.name, false) {
					continue
				}
				pair(ci, ri)
				break
			}
		}

		// Pass 4: FIFO fallback when either side omits function name, without
		// overriding conflicting explicit IDs or mis-pairing different names.
		for ci, c := range waveCalls {
			if callMatched[ci] {
				continue
			}
			for ri, r := range waveResults {
				if resMatched[ri] {
					continue
				}
				if c.name != "" && r.name != "" {
					continue
				}
				if c.explicitID != "" && r.explicitID != "" {
					continue
				}
				if c.explicitID == "" && r.explicitID == "" && !canPairIDLess(c.name, r.name, true) {
					continue
				}
				pair(ci, ri)
				break
			}
		}

		// Pass 5: assign IDs to remaining unmatched calls and orphaned results.
		for ci, c := range waveCalls {
			if callMatched[ci] {
				continue
			}
			if c.explicitID != "" {
				plan.callIDs[c.slot] = c.explicitID
			} else {
				plan.callIDs[c.slot] = allocID()
			}
		}
		for ri, r := range waveResults {
			if resMatched[ri] {
				continue
			}
			if r.explicitID != "" {
				plan.resultIDs[r.slot] = r.explicitID
			} else {
				plan.resultIDs[r.slot] = allocID()
			}
		}

		waveCalls = waveCalls[:0]
		waveResults = waveResults[:0]
		waveHasResults = false
	}

	callSlot := 0
	resSlot := 0
	contents.ForEach(func(_, content ojson.Result) bool {
		role := content.Get("role").String()
		contentHasCall := false
		contentHasResult := false
		contentHasOther := false

		content.Get("parts").ForEach(func(_, part ojson.Result) bool {
			if fc := translatorcommon.GeminiPartFunctionCall(part); fc.Exists() {
				if waveHasResults {
					resolveWave()
				}
				waveCalls = append(waveCalls, geminiInteractionsToolRef{
					slot:       callSlot,
					name:       strings.TrimSpace(fc.Get("name").String()),
					explicitID: geminiToolPartExplicitID(fc),
				})
				callSlot++
				contentHasCall = true
				return true
			}
			if fr := translatorcommon.GeminiPartFunctionResponse(part); fr.Exists() {
				waveHasResults = true
				waveResults = append(waveResults, geminiInteractionsToolRef{
					slot:       resSlot,
					name:       strings.TrimSpace(fr.Get("name").String()),
					explicitID: geminiToolPartExplicitID(fr),
				})
				resSlot++
				contentHasResult = true
				return true
			}
			if geminiPartHasSendableNonToolContent(part) {
				contentHasOther = true
			}
			return true
		})

		if role != "model" {
			// A non-tool user turn after pending calls ends the abandoned wave.
			if !contentHasResult && !contentHasCall && contentHasOther && len(waveCalls) > 0 && !waveHasResults {
				resolveWave()
			}
		} else {
			// A model reply turn without new tool calls completes the current wave.
			if !contentHasCall && !contentHasResult && contentHasOther && waveHasResults {
				resolveWave()
			}
		}
		return true
	})
	resolveWave()

	return plan
}

func geminiPartHasSendableNonToolContent(part ojson.Result) bool {
	if text := part.Get("text"); text.Exists() {
		if text.String() != "" {
			return true
		}
		return part.Get("thought").Bool() || interactionsThoughtSignature(part) != ""
	}
	if part.Get("inlineData").IsObject() || part.Get("inline_data").IsObject() {
		return true
	}
	if fileData := geminiPartFileData(part); fileData.IsObject() {
		if firstNonEmptyString(fileData.Get("fileUri").String(), fileData.Get("file_uri").String()) != "" {
			return true
		}
	}
	return interactionsThoughtSignature(part) != ""
}

func geminiRequestFunctionCallToInteractionsSteps(part, fc ojson.Result, callID string) [][]byte {
	var steps [][]byte
	if sig := interactionsThoughtSignature(part); sig != "" {
		steps = append(steps, geminiThoughtStepJSON(sig, ""))
	}
	stepDoc := ojson.NewDocString(`{"type":"function_call","id":"","name":"","arguments":{}}`)
	_ = stepDoc.Set("id", callID)
	_ = stepDoc.Set("name", fc.Get("name").String())
	if args := fc.Get("args"); args.Exists() {
		_ = stepDoc.SetRaw("arguments", args.Raw)
	}
	steps = append(steps, stepDoc.Bytes())
	return steps
}

func geminiRequestFunctionResultToInteractionsStep(fr ojson.Result, callID string) []byte {
	stepDoc := ojson.NewDocString(`{"type":"function_result","call_id":"","name":"","result":{}}`)
	_ = stepDoc.Set("call_id", callID)
	_ = stepDoc.Set("name", fr.Get("name").String())
	setInteractionsResultFromGeminiFunctionResponse(stepDoc, "result", fr)
	return stepDoc.Bytes()
}

func geminiPartToInteractionsSteps(part ojson.Result) [][]byte {
	sig := interactionsThoughtSignature(part)
	if fc := part.Get("functionCall"); fc.Exists() {
		var steps [][]byte
		if sig != "" {
			steps = append(steps, geminiThoughtStepJSON(sig, ""))
		}
		stepDoc := ojson.NewDocString(`{"type":"function_call","name":"","arguments":{}}`)
		_ = stepDoc.Set("name", fc.Get("name").String())
		if id := fc.Get("id"); id.Exists() {
			_ = stepDoc.Set("call_id", id.String())
		} else if callID := fc.Get("call_id"); callID.Exists() {
			_ = stepDoc.Set("call_id", callID.String())
		}
		if args := fc.Get("args"); args.Exists() {
			_ = stepDoc.SetRaw("arguments", args.Raw)
		}
		steps = append(steps, stepDoc.Bytes())
		return steps
	}
	if fr := translatorcommon.GeminiPartFunctionResponse(part); fr.Exists() {
		stepDoc := ojson.NewDocString(`{"type":"function_result","name":"","result":{}}`)
		_ = stepDoc.Set("name", fr.Get("name").String())
		if id := fr.Get("id"); id.Exists() {
			_ = stepDoc.Set("call_id", id.String())
		} else if callID := fr.Get("call_id"); callID.Exists() {
			_ = stepDoc.Set("call_id", callID.String())
		}
		setInteractionsResultFromGeminiFunctionResponse(stepDoc, "result", fr)
		return [][]byte{stepDoc.Bytes()}
	}
	if text := part.Get("text"); text.Exists() {
		if part.Get("thought").Bool() {
			return [][]byte{geminiThoughtStepJSON(sig, text.String())}
		}
		if text.String() == "" {
			if sig != "" {
				return [][]byte{geminiThoughtStepJSON(sig, "")}
			}
			return nil
		}
		step := []byte(`{"type":"model_output","content":[]}`)
		item := []byte(`{"text":""}`)
		item, _ = ojson.SetBytes(item, "text", text.String())
		step = translatorcommon.SetRawArrayItems(step, "content", [][]byte{item})
		var steps [][]byte
		steps = append(steps, step)
		if sig != "" {
			steps = append(steps, geminiThoughtStepJSON(sig, ""))
		}
		return steps
	}
	if inline := part.Get("inlineData"); inline.Exists() {
		mimeType := inline.Get("mimeType").String()
		if mimeType == "" {
			mimeType = inline.Get("mime_type").String()
		}
		item := geminiInlineDataToInteractionsContent(mimeType, inline.Get("data").String())
		step := []byte(`{"type":"model_output","content":[]}`)
		step = translatorcommon.SetRawArrayItems(step, "content", [][]byte{item})
		var steps [][]byte
		steps = append(steps, step)
		if sig != "" {
			steps = append(steps, geminiThoughtStepJSON(sig, ""))
		}
		return steps
	}
	if inline := part.Get("inline_data"); inline.Exists() {
		item := geminiInlineDataToInteractionsContent(inline.Get("mime_type").String(), inline.Get("data").String())
		step := []byte(`{"type":"model_output","content":[]}`)
		step = translatorcommon.SetRawArrayItems(step, "content", [][]byte{item})
		var steps [][]byte
		steps = append(steps, step)
		if sig != "" {
			steps = append(steps, geminiThoughtStepJSON(sig, ""))
		}
		return steps
	}
	if sig != "" {
		return [][]byte{geminiThoughtStepJSON(sig, "")}
	}
	return nil
}

func geminiThoughtStepJSON(sig, text string) []byte {
	stepDoc := ojson.NewDocString(`{"type":"thought"}`)
	if sig != "" {
		_ = stepDoc.Set("signature", sig)
	}
	if text != "" {
		item := []byte(`{"text":""}`)
		item, _ = ojson.SetBytes(item, "text", text)
		translatorcommon.SetRawArrayItemsDoc(stepDoc, "content", [][]byte{item})
	}
	return stepDoc.Bytes()
}

func isEmptyGeminiInteractionsResponseObject(v ojson.Result) bool {
	if !v.Exists() {
		return true
	}
	if v.IsObject() {
		empty := true
		v.ForEach(func(_, _ ojson.Result) bool {
			empty = false
			return false
		})
		return empty
	}
	return strings.TrimSpace(v.Raw) == ""
}

func geminiInteractionsResponseHasOnlyResultKey(response ojson.Result) bool {
	if !response.IsObject() {
		return false
	}
	hasResult := false
	onlyResult := true
	response.ForEach(func(key, _ ojson.Result) bool {
		if key.String() == "result" {
			hasResult = true
			return true
		}
		onlyResult = false
		return false
	})
	return hasResult && onlyResult
}

func interactionsTextContentItem(text string) []byte {
	textDoc := ojson.NewDocString(`{"type":"text","text":""}`)
	_ = textDoc.Set("text", text)
	return textDoc.Bytes()
}

func setInteractionsResultFromGeminiFunctionResponse(doc *ojson.Doc, path string, fr ojson.Result) {
	var nestedItems [][]byte
	if frParts := fr.Get("parts"); frParts.Exists() && frParts.IsArray() {
		frParts.ForEach(func(_, nested ojson.Result) bool {
			if text := nested.Get("text"); text.Exists() && text.String() == "" {
				return true
			}
			if item := geminiPartToInteractionsContent(nested); len(item) > 0 {
				nestedItems = append(nestedItems, item)
			}
			return true
		})
	}

	response := fr.Get("response")
	if len(nestedItems) > 0 {
		items := make([][]byte, 0, len(nestedItems)+1)
		if !isEmptyGeminiInteractionsResponseObject(response) {
			if res := response.Get("result"); res.Exists() && geminiInteractionsResponseHasOnlyResultKey(response) {
				if res.Type == ojson.String {
					if strings.TrimSpace(res.String()) != "" {
						items = append(items, interactionsTextContentItem(res.String()))
					}
				} else if raw := strings.TrimSpace(res.Raw); raw != "" {
					items = append(items, interactionsTextContentItem(raw))
				}
			} else {
				items = append(items, interactionsTextContentItem(response.Raw))
			}
		}
		items = append(items, nestedItems...)
		_ = doc.SetRawBytes(path, translatorcommon.JoinRawArray(items))
		return
	}

	if response.Exists() {
		_ = doc.SetRaw(path, response.Raw)
	}
}

func geminiPartToInteractionsStep(part ojson.Result) []byte {
	steps := geminiPartToInteractionsSteps(part)
	if len(steps) == 0 {
		return nil
	}
	for _, s := range steps {
		if ojson.GetBytesNoCopy(s, "type").String() == "function_call" {
			return s
		}
	}
	return steps[0]
}

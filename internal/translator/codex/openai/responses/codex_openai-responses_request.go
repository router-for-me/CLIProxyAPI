package responses

import (
	"bytes"
	"context"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

func ConvertOpenAIResponsesRequestToCodex(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	doc, _, errConvert := convertOpenAIResponsesRequestToCodexDoc(modelName, inputRawJSON, stream)
	if errConvert != nil || doc == nil {
		return inputRawJSON, errConvert
	}
	return doc.Bytes(), nil
}

// ConvertOpenAIResponsesRequestToCodexDoc performs OpenAI Responses to Codex
// request normalization in place on an *ojson.Doc without serializing the full
// body when downstream stages continue mutating the document.
func ConvertOpenAIResponsesRequestToCodexDoc(_ context.Context, req sdktranslator.RequestEnvelope) sdktranslator.RequestDocEnvelope {
	doc, inputItems, errConvert := convertOpenAIResponsesRequestToCodexDoc(req.Model, req.Body, req.Stream)
	return sdktranslator.RequestDocEnvelope{
		Format:     req.Format,
		Model:      req.Model,
		Stream:     req.Stream,
		Doc:        doc,
		InputItems: inputItems,
		ModelInfo:  req.ModelInfo,
		Err:        errConvert,
	}
}

func convertOpenAIResponsesRequestToCodexDoc(modelName string, inputRawJSON []byte, _ bool) (*ojson.Doc, []ojson.Result, error) {
	rawJSON := inputRawJSON
	var doc *ojson.Doc
	ensureDoc := func() *ojson.Doc {
		if doc == nil {
			doc = ojson.NewDoc(rawJSON)
		}
		return doc
	}

	inputResult := util.GetGJSONBytesNoCopy(rawJSON, "input")
	if inputResult.Type == ojson.String {
		input, _ := ojson.SetBytes([]byte(`[{"type":"message","role":"user","content":[{"type":"input_text","text":""}]}]`), "0.content.0.text", inputResult.String())
		_ = ensureDoc().SetRawBytes("input", input)
		inputResult = util.ParseGJSONBytesNoCopy(input)
	}

	setCodexRequiredBoolDoc(rawJSON, ensureDoc, "stream", true)
	setCodexRequiredBoolDoc(rawJSON, ensureDoc, "store", false)
	if ojson.GetBytesNoCopy(rawJSON, "parallel_tool_calls").Type != ojson.False {
		setCodexRequiredBoolDoc(rawJSON, ensureDoc, "parallel_tool_calls", true)
	}
	setCodexRequiredIncludeDoc(rawJSON, ensureDoc)
	// Preserve max_output_tokens and fill it from legacy token limits when unset.
	if maxOutputTokens := ojson.GetBytesNoCopy(rawJSON, "max_output_tokens"); !maxOutputTokens.Exists() || maxOutputTokens.Type == ojson.Null {
		for _, path := range []string{"max_completion_tokens", "max_tokens"} {
			if v := ojson.GetBytesNoCopy(rawJSON, path); v.Type == ojson.Number {
				_ = ensureDoc().Set("max_output_tokens", v.Int())
				break
			}
		}
	}
	deleteCodexRequestFieldsDoc(rawJSON, ensureDoc, "max_completion_tokens", "max_tokens", "temperature", "top_p")
	if serviceTier := ojson.GetBytesNoCopy(rawJSON, "service_tier"); serviceTier.Exists() {
		if tier := translatorcommon.NormalizeCodexServiceTier(serviceTier); tier == "" {
			_ = ensureDoc().Delete("service_tier")
		} else if serviceTier.String() != tier {
			_ = ensureDoc().Set("service_tier", tier)
		}
	}

	deleteCodexRequestFieldsDoc(rawJSON, ensureDoc, "truncation", "prompt_cache_options", "prompt_cache_retention")
	inputResult = stripCodexResponsesCacheBreakpointsDoc(rawJSON, inputResult, ensureDoc)
	applyResponsesCompactionCompatibilityDoc(rawJSON, ensureDoc)

	// Delete the user field as it is not supported by the Codex upstream.
	deleteCodexRequestFieldsDoc(rawJSON, ensureDoc, "user")

	var editedInputIndices []int
	markInputEdited := func(idx int) {
		editedInputIndices = append(editedInputIndices, idx)
	}

	// Convert role "system" to "developer" in input array to comply with Codex API requirements.
	convertSystemRoleToDeveloperDocWithCallback(inputResult, ensureDoc, markInputEdited)
	normalizeCodexBuiltinToolsDoc(rawJSON, ensureDoc)
	normalizeEmptyFunctionCallArgumentsDocWithCallback(inputResult, ensureDoc, markInputEdited)
	translatorcommon.SanitizeOrphanResponsesToolOutputsInputDocWithCallback(inputResult, ensureDoc, markInputEdited)

	if doc == nil {
		return nil, nil, nil
	}
	var inputItems []ojson.Result
	if len(editedInputIndices) > 0 && inputResult.IsArray() {
		inputItems = inputResult.Array()
		for _, idx := range editedInputIndices {
			if idx >= 0 && idx < len(inputItems) {
				inputItems[idx] = doc.Get("input." + strconv.Itoa(idx))
			}
		}
	}
	return doc, inputItems, nil
}

// normalizeEmptyFunctionCallArgumentsDoc rewrites blank string arguments on
// history function_call items to "{}". Some Responses clients serialize
// parameter-less tool calls as an empty string, which strict Codex Responses
// upstreams reject with "`arguments` must be valid JSON". Only blank strings
// are touched: non-empty strings (even invalid JSON) pass through unchanged
// so other errors keep their original shape, and custom_tool_call items use
// the separate input field and are never affected.
func normalizeEmptyFunctionCallArgumentsDoc(inputResult ojson.Result, ensureDoc func() *ojson.Doc) {
	normalizeEmptyFunctionCallArgumentsDocWithCallback(inputResult, ensureDoc, nil)
}

func normalizeEmptyFunctionCallArgumentsDocWithCallback(inputResult ojson.Result, ensureDoc func() *ojson.Doc, onEdit func(index int)) {
	if !inputResult.IsArray() {
		return
	}
	idx := 0
	inputResult.ForEach(func(_, item ojson.Result) bool {
		if item.IsObject() && item.Get("type").String() == "function_call" {
			if args := item.Get("arguments"); args.Type == ojson.String && strings.TrimSpace(args.String()) == "" {
				if errSet := ensureDoc().Set("input."+strconv.Itoa(idx)+".arguments", "{}"); errSet == nil && onEdit != nil {
					onEdit(idx)
				}
			}
		}
		idx++
		return true
	})
}

func setCodexRequiredBoolDoc(rawJSON []byte, ensureDoc func() *ojson.Doc, path string, value bool) {
	current := ojson.GetBytesNoCopy(rawJSON, path)
	if value && current.Type == ojson.True || !value && current.Type == ojson.False {
		return
	}
	_ = ensureDoc().Set(path, value)
}

const codexRequiredIncludeReasoning = "reasoning.encrypted_content"

// codexAllowedOptionalIncludes lists the Codex-verified optional include values
// preserved by the Responses-to-Codex translator in canonical order.
var codexAllowedOptionalIncludes = [...]string{
	"web_search_call.action.sources",
	"web_search_call.results",
	"output.encrypted_content",
}

func codexAllowedOptionalIncludeIndex(value string) int {
	for i, allowed := range codexAllowedOptionalIncludes {
		if value == allowed {
			return i
		}
	}
	return -1
}

func setCodexRequiredIncludeDoc(rawJSON []byte, ensureDoc func() *ojson.Doc) {
	current := ojson.GetBytesNoCopy(rawJSON, "include")
	var present [len(codexAllowedOptionalIncludes)]bool
	hasOptional := false
	if current.IsArray() {
		values := current.Array()
		hasReasoning := false
		alreadyCanonical := len(values) > 0 && values[0].Type == ojson.String && values[0].String() == codexRequiredIncludeReasoning
		lastOptionalIdx := -1
		for i, value := range values {
			if value.Type != ojson.String {
				alreadyCanonical = false
				continue
			}
			entry := value.String()
			if entry == codexRequiredIncludeReasoning {
				if i != 0 || hasReasoning {
					alreadyCanonical = false
				}
				hasReasoning = true
				continue
			}
			optIdx := codexAllowedOptionalIncludeIndex(entry)
			if optIdx < 0 {
				alreadyCanonical = false
				continue
			}
			if present[optIdx] || optIdx <= lastOptionalIdx {
				alreadyCanonical = false
			}
			present[optIdx] = true
			hasOptional = true
			lastOptionalIdx = optIdx
		}
		if alreadyCanonical && hasReasoning {
			return
		}
	}

	if !hasOptional {
		_ = ensureDoc().SetRawBytes("include", []byte(`["reasoning.encrypted_content"]`))
		return
	}
	encoded := make([]byte, 0, 128)
	encoded = append(encoded, `["reasoning.encrypted_content"`...)
	for i, allowed := range codexAllowedOptionalIncludes {
		if !present[i] {
			continue
		}
		encoded = append(encoded, `,"`...)
		encoded = append(encoded, allowed...)
		encoded = append(encoded, '"')
	}
	encoded = append(encoded, ']')
	_ = ensureDoc().SetRawBytes("include", encoded)
}

func deleteCodexRequestFieldsDoc(rawJSON []byte, ensureDoc func() *ojson.Doc, paths ...string) {
	for _, path := range paths {
		if !ojson.GetBytesNoCopy(rawJSON, path).Exists() {
			continue
		}
		_ = ensureDoc().Delete(path)
	}
}

// stripCodexResponsesCacheBreakpointsDoc removes any "prompt_cache_breakpoint" hint
// attached to input items: inside content-part arrays (message input[].content[]
// and function_call_output input[].output[]) or as an item-level field. Some
// clients (e.g. GitHub Copilot CLI) attach this field per content item when
// targeting the OpenAI Responses format. Codex Responses rejects it outright:
// {"error":{"message":"prompt_cache_breakpoint is not supported on this model", ...}}.
// The top-level prompt_cache_options strip above does not cover these nested cases.
func stripCodexResponsesCacheBreakpointsDoc(rawJSON []byte, input ojson.Result, ensureDoc func() *ojson.Doc) ojson.Result {
	if !bytes.Contains(rawJSON, []byte(`"prompt_cache_breakpoint"`)) {
		return input
	}
	if !input.IsArray() {
		return input
	}

	inputItems := input.Array()
	if len(inputItems) == 0 {
		return input
	}

	var rebuiltInput [][]byte
	startRebuild := func(idx int) {
		if rebuiltInput != nil {
			return
		}
		rebuiltInput = make([][]byte, 0, len(inputItems))
		for i := 0; i < idx; i++ {
			rebuiltInput = append(rebuiltInput, []byte(inputItems[i].Raw))
		}
	}
	for idx, item := range inputItems {
		if !strings.Contains(item.Raw, "prompt_cache_breakpoint") && !strings.Contains(item.Raw, "\\u") {
			if rebuiltInput != nil {
				rebuiltInput = append(rebuiltInput, []byte(item.Raw))
			}
			continue
		}
		var itemDoc *ojson.Doc
		ensureItemDoc := func() *ojson.Doc {
			if itemDoc == nil {
				itemDoc = ojson.NewDocString(item.Raw)
			}
			return itemDoc
		}
		itemChanged := false
		for _, arrayPath := range []string{"content", "output"} {
			arrayResult := item.Get(arrayPath)
			if !arrayResult.IsArray() {
				continue
			}
			updatedArray, arrayChanged := stripPromptCacheBreakpointFromContent(arrayResult)
			if !arrayChanged {
				continue
			}
			if errSet := ensureItemDoc().SetRawBytes(arrayPath, updatedArray); errSet == nil {
				itemChanged = true
			}
		}
		if item.Get("prompt_cache_breakpoint").Exists() {
			if errDelete := ensureItemDoc().Delete("prompt_cache_breakpoint"); errDelete == nil {
				itemChanged = true
			}
		}
		if itemChanged && itemDoc != nil {
			startRebuild(idx)
			rebuiltInput = append(rebuiltInput, itemDoc.Bytes())
		} else if rebuiltInput != nil {
			rebuiltInput = append(rebuiltInput, []byte(item.Raw))
		}
	}
	if rebuiltInput == nil {
		return input
	}

	joined := translatorcommon.JoinRawArray(rebuiltInput)
	_ = ensureDoc().SetRawBytes("input", joined)
	return util.ParseGJSONBytesNoCopy(joined)
}

// stripPromptCacheBreakpointFromContent removes "prompt_cache_breakpoint" from each
// content part that carries it and reports whether anything changed.
func stripPromptCacheBreakpointFromContent(content ojson.Result) ([]byte, bool) {
	parts := content.Array()
	hasBreakpoint := false
	for _, part := range parts {
		if part.Get("prompt_cache_breakpoint").Exists() {
			hasBreakpoint = true
			break
		}
	}
	if !hasBreakpoint {
		return nil, false
	}

	changed := false
	rebuiltParts := make([][]byte, 0, len(parts))
	for _, part := range parts {
		partRaw := []byte(part.Raw)
		if part.Get("prompt_cache_breakpoint").Exists() {
			if updated, errDelete := ojson.DeleteBytes(partRaw, "prompt_cache_breakpoint"); errDelete == nil {
				partRaw = updated
				changed = true
			}
		}
		rebuiltParts = append(rebuiltParts, partRaw)
	}
	if !changed {
		return nil, false
	}
	return translatorcommon.JoinRawArray(rebuiltParts), true
}

// applyResponsesCompactionCompatibility handles OpenAI Responses context_management.compaction
// for Codex upstream compatibility.
//
// Codex /responses currently rejects context_management with:
// {"detail":"Unsupported parameter: context_management"}.
//
// Compatibility strategy:
// 1) Remove context_management before forwarding to Codex upstream.
func applyResponsesCompactionCompatibilityDoc(rawJSON []byte, ensureDoc func() *ojson.Doc) {
	if !ojson.GetBytesNoCopy(rawJSON, "context_management").Exists() {
		return
	}
	_ = ensureDoc().Delete("context_management")
}

// convertSystemRoleToDeveloper traverses the input array and converts any message items
// with role "system" to role "developer". This is necessary because Codex API does not
// accept "system" role in the input array.
func convertSystemRoleToDeveloper(rawJSON []byte) []byte {
	return convertSystemRoleToDeveloperWithInput(rawJSON, util.GetGJSONBytesNoCopy(rawJSON, "input"))
}

func convertSystemRoleToDeveloperDoc(inputResult ojson.Result, ensureDoc func() *ojson.Doc) {
	convertSystemRoleToDeveloperDocWithCallback(inputResult, ensureDoc, nil)
}

func convertSystemRoleToDeveloperDocWithCallback(inputResult ojson.Result, ensureDoc func() *ojson.Doc, onEdit func(index int)) {
	if !inputResult.IsArray() {
		return
	}
	idx := 0
	inputResult.ForEach(func(_, item ojson.Result) bool {
		if item.IsObject() && item.Get("role").String() == "system" {
			if errSet := ensureDoc().Set("input."+strconv.Itoa(idx)+".role", "developer"); errSet == nil && onEdit != nil {
				onEdit(idx)
			}
		}
		idx++
		return true
	})
}

func convertSystemRoleToDeveloperWithInput(rawJSON []byte, inputResult ojson.Result) []byte {
	var doc *ojson.Doc
	ensureDoc := func() *ojson.Doc {
		if doc == nil {
			doc = ojson.NewDoc(rawJSON)
		}
		return doc
	}
	convertSystemRoleToDeveloperDoc(inputResult, ensureDoc)
	if doc == nil {
		return rawJSON
	}
	return doc.Bytes()
}

// normalizeCodexBuiltinToolsDoc rewrites legacy/preview built-in tool variants to the
// stable names expected by the current Codex upstream.
func normalizeCodexBuiltinToolsDoc(rawJSON []byte, ensureDoc func() *ojson.Doc) {
	normalizeCodexBuiltinToolArrayDoc(rawJSON, ensureDoc, "tools")
	normalizeCodexBuiltinToolAtPathDoc(rawJSON, ensureDoc, "tool_choice.type")
	normalizeCodexBuiltinToolArrayDoc(rawJSON, ensureDoc, "tool_choice.tools")
}

func normalizeCodexBuiltinToolArrayDoc(rawJSON []byte, ensureDoc func() *ojson.Doc, path string) {
	tools := ojson.GetBytesNoCopy(rawJSON, path)
	if !tools.IsArray() {
		return
	}

	changed := false
	var toolItems [][]byte
	tools.ForEach(func(_, tool ojson.Result) bool {
		item := []byte(tool.Raw)
		currentType := tool.Get("type").String()
		normalizedType := normalizeCodexBuiltinToolType(currentType)
		if normalizedType != "" {
			updated, errSetType := ojson.SetBytes(item, "type", normalizedType)
			if errSetType == nil {
				item = updated
				changed = true
				log.Debugf("codex responses: normalized builtin tool type at %s.%d.type from %q to %q", path, len(toolItems), currentType, normalizedType)
			}
		}
		toolItems = append(toolItems, item)
		return true
	})
	if !changed {
		return
	}

	_ = ensureDoc().SetRawBytes(path, translatorcommon.JoinRawArray(toolItems))
}

func normalizeCodexBuiltinToolAtPathDoc(rawJSON []byte, ensureDoc func() *ojson.Doc, path string) {
	currentType := ojson.GetBytesNoCopy(rawJSON, path).String()
	normalizedType := normalizeCodexBuiltinToolType(currentType)
	if normalizedType == "" {
		return
	}

	if errSet := ensureDoc().Set(path, normalizedType); errSet != nil {
		return
	}

	log.Debugf("codex responses: normalized builtin tool type at %s from %q to %q", path, currentType, normalizedType)
}

// normalizeCodexBuiltinToolType centralizes the current known Codex Responses
// built-in tool alias compatibility. If Codex introduces more legacy aliases,
// extend this helper instead of adding path-specific rewrite logic elsewhere.
func normalizeCodexBuiltinToolType(toolType string) string {
	switch toolType {
	case "web_search_preview", "web_search_preview_2025_03_11":
		return "web_search"
	default:
		return ""
	}
}

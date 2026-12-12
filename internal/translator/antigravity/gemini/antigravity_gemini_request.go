// Package gemini provides request translation functionality for Antigravity to Gemini API compatibility.
// It handles parsing and transforming Antigravity API requests into Gemini API format,
// extracting model information, system instructions, message contents, and tool declarations.
// The package performs JSON data transformation to ensure compatibility
// between Antigravity API format and Gemini API's expected format.
package gemini

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/translator/gemini/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

// ConvertGeminiRequestToAntigravity parses and transforms a Antigravity API request into Gemini API format.
// It extracts the model name, system instruction, message contents, and tool declarations
// from the raw JSON request and returns them in the format expected by the Gemini API.
// The function performs the following transformations:
// 1. Extracts the model information from the request
// 2. Restructures the JSON to match Gemini API format
// 3. Converts system instructions to the expected format
// 4. Fixes CLI tool response format and grouping
//
// Parameters:
//   - modelName: The name of the model to use for the request (unused in current implementation)
//   - rawJSON: The raw JSON request data from the Antigravity API
//   - stream: A boolean indicating if the request is for a streaming response (unused in current implementation)
//
// Returns:
//   - []byte: The transformed request data in Gemini API format
func ConvertGeminiRequestToAntigravity(modelName string, inputRawJSON []byte, _ bool) ([]byte, error) {
	if len(inputRawJSON) == 0 {
		return []byte{}, nil
	}
	functionNameMap := util.SanitizedFunctionNameMap(inputRawJSON)
	reqDoc := ojson.NewDoc(inputRawJSON)
	if errMedia := ValidateAntigravityGeminiMedia(reqDoc.Get("@this")); errMedia != nil {
		return nil, errMedia
	}
	if reqDoc.Get("model").Exists() {
		_ = reqDoc.Delete("model")
	}

	if _, errFixCLIToolResponse := fixCLIToolResponseDocAt(reqDoc, ""); errFixCLIToolResponse != nil {
		return []byte{}, nil
	}

	if systemInstructionResult := reqDoc.Get("system_instruction"); systemInstructionResult.Exists() {
		_ = reqDoc.SetRaw("systemInstruction", systemInstructionResult.Raw)
		_ = reqDoc.Delete("system_instruction")
	}
	signature.SanitizeGeminiSystemInstructionDoc(reqDoc, "contents")

	normalizeGeminiGenerationConfigResponseSchemaDocAt(reqDoc, "")

	// Normalize roles in request.contents: default to valid values if missing/invalid.
	// The contents array is only materialized when a role actually changes; copying
	// every content up front duplicates the whole payload for large inline data.
	contents := reqDoc.Get("contents")
	if contents.IsArray() && geminiContentRolesNeedNormalization(contents) {
		contentItems := translatorcommon.NewRawArrayItems(contents.Get("#").Int())
		previousRole := ""
		contents.ForEach(func(_, value ojson.Result) bool {
			role := value.Get("role").String()
			content := []byte(value.Raw)
			if role != "user" && role != "model" {
				if translatorcommon.ContentHasGeminiFunctionResponse([]byte(value.Raw)) {
					role = "user"
				} else if previousRole == "" || previousRole == "model" {
					role = "user"
				} else {
					role = "model"
				}
				content, _ = ojson.SetBytes(content, "role", role)
			}
			previousRole = role
			contentItems = append(contentItems, content)
			return true
		})
		_ = reqDoc.SetRawBytes("contents", translatorcommon.JoinRawArray(contentItems))
	}

	toolsResult := reqDoc.Get("tools")
	if toolsResult.IsArray() {
		seenFunctionNames := make(map[string]struct{})
		toolsChanged := false
		var toolItems [][]byte
		toolsResult.ForEach(func(toolIndex, tool ojson.Result) bool {
			toolJSON := []byte(tool.Raw)
			toolChanged := false
			for _, key := range []string{"functionDeclarations", "function_declarations"} {
				declarations := tool.Get(key)
				if !declarations.IsArray() {
					continue
				}

				declarationsChanged := false
				var declarationItems [][]byte
				declarations.ForEach(func(_, declaration ojson.Result) bool {
					nameResult := declaration.Get("name")
					originalName := nameResult.String()
					mappedName := util.MapSanitizedFunctionName(functionNameMap, originalName)
					if mappedName != "" {
						if _, exists := seenFunctionNames[mappedName]; exists {
							declarationsChanged = true
							return true
						}
						seenFunctionNames[mappedName] = struct{}{}
					}

					var declarationDoc *ojson.Doc
					ensureDeclDoc := func() *ojson.Doc {
						if declarationDoc == nil {
							declarationDoc = ojson.NewDocString(declaration.Raw)
						}
						return declarationDoc
					}
					if nameResult.Type != ojson.String || mappedName != originalName {
						_ = ensureDeclDoc().Set("name", mappedName)
						declarationsChanged = true
					}
					if parameters := declaration.Get("parameters"); parameters.Exists() {
						normalizedParams := util.NormalizeJSONSchemaNumericConstraints(parameters.Raw)
						_ = ensureDeclDoc().SetRaw("parametersJsonSchema", normalizedParams)
						_ = ensureDeclDoc().Delete("parameters")
						declarationsChanged = true
					} else if parametersJSONSchema := declaration.Get("parametersJsonSchema"); parametersJSONSchema.Exists() {
						if normalizedParams := util.NormalizeJSONSchemaNumericConstraints(parametersJSONSchema.Raw); normalizedParams != parametersJSONSchema.Raw {
							_ = ensureDeclDoc().SetRaw("parametersJsonSchema", normalizedParams)
							declarationsChanged = true
						}
					} else if parametersJSONSchema := declaration.Get("parameters_json_schema"); parametersJSONSchema.Exists() {
						if normalizedParams := util.NormalizeJSONSchemaNumericConstraints(parametersJSONSchema.Raw); normalizedParams != parametersJSONSchema.Raw {
							_ = ensureDeclDoc().SetRaw("parameters_json_schema", normalizedParams)
							declarationsChanged = true
						}
					}
					if declarationDoc != nil {
						declarationItems = append(declarationItems, declarationDoc.Bytes())
					} else {
						declarationItems = append(declarationItems, []byte(declaration.Raw))
					}
					return true
				})
				if declarationsChanged {
					var errSet error
					toolJSON, errSet = ojson.SetRawBytes(toolJSON, key, translatorcommon.JoinRawArray(declarationItems))
					if errSet != nil {
						log.Warnf("failed to normalize function declarations in tool %d: %v", toolIndex.Int(), errSet)
					} else {
						toolChanged = true
					}
				}
			}
			toolsChanged = toolsChanged || toolChanged
			toolItems = append(toolItems, toolJSON)
			return true
		})
		if toolsChanged {
			_ = reqDoc.SetRawBytes("tools", translatorcommon.JoinRawArray(toolItems))
		}
		removeEmptyGeminiFunctionToolsDocAt(reqDoc, "")
	}
	rewriteGeminiFunctionNamesDocAt(reqDoc, "", functionNameMap)

	if util.IsClaudeModel(modelName) {
		SanitizeAntigravityClaudeGeminiRequestSignaturesDocAt(modelName, reqDoc, "")
		ensureAntigravityClaudeFunctionCallIDsDocAt(modelName, reqDoc, "")
	} else {
		signature.SanitizeGeminiRequestThoughtSignaturesDoc(reqDoc, "contents")
	}

	normalizeAntigravityMediaFieldsDocAt(reqDoc, "")
	common.AttachDefaultSafetySettingsDoc(reqDoc, "safetySettings")
	normalizeAntigravityRequestDocAt(reqDoc, "")

	modelJSON, _ := json.Marshal(modelName)
	out := make([]byte, 0, 34+len(modelJSON)+reqDoc.Len())
	out = append(out, `{"project":"","request":`...)
	out = reqDoc.AppendTo(out)
	out = append(out, `,"model":`...)
	out = append(out, modelJSON...)
	out = append(out, '}')
	return out, nil
}

func normalizeAntigravityMediaFieldsDocAt(doc *ojson.Doc, prefix string) {
	contentsPath := prefix + "contents"
	for contentIndex, content := range doc.Get(contentsPath).Array() {
		partsPath := fmt.Sprintf("%s.%d.parts", contentsPath, contentIndex)
		normalizeAntigravityPartsDocAt(doc, content.Get("parts"), partsPath)
	}

	systemPartsPath := prefix + "systemInstruction.parts"
	normalizeAntigravityPartsDocAt(doc, doc.Get(systemPartsPath), systemPartsPath)
}

func normalizeAntigravityPartsDocAt(doc *ojson.Doc, parts ojson.Result, partsPath string) {
	if !parts.IsArray() {
		return
	}
	for partIndex, part := range parts.Array() {
		partPath := fmt.Sprintf("%s.%d", partsPath, partIndex)
		if antigravityMediaFieldNeedsNormalization(part, "inline_data", "inlineData") {
			normalizeAntigravityMediaFieldDoc(doc, partPath, "inline_data", "inlineData")
		}
		if antigravityMediaFieldNeedsNormalization(part, "file_data", "fileData") {
			normalizeAntigravityMediaFieldDoc(doc, partPath, "file_data", "fileData")
		}
		for _, field := range []string{"functionResponse", "function_response"} {
			if functionParts := part.Get(field + ".parts"); functionParts.IsArray() {
				normalizeAntigravityPartsDocAt(doc, functionParts, partPath+"."+field+".parts")
			}
		}
	}
}

func antigravityMediaFieldNeedsNormalization(part ojson.Result, snakeName, camelName string) bool {
	if part.Get(snakeName).Exists() {
		return true
	}
	media := part.Get(camelName)
	if !media.Exists() {
		return false
	}
	return media.Get("mime_type").Exists() || (camelName == "fileData" && media.Get("file_uri").Exists())
}

func normalizeAntigravityMediaFieldDoc(doc *ojson.Doc, partPath, snakeName, camelName string) {
	snakePath := partPath + "." + snakeName
	camelPath := partPath + "." + camelName
	if snake := doc.Get(snakePath); snake.Exists() {
		if !doc.Get(camelPath).Exists() {
			_ = doc.SetRaw(camelPath, snake.Raw)
		}
		_ = doc.Delete(snakePath)
	}

	if media := doc.Get(camelPath); media.Exists() {
		normalizeAntigravityMediaKeyDoc(doc, camelPath, "mime_type", "mimeType")
		if camelName == "fileData" {
			normalizeAntigravityMediaKeyDoc(doc, camelPath, "file_uri", "fileUri")
		}
	}
}

func normalizeAntigravityMediaKeyDoc(doc *ojson.Doc, basePath, snakeName, camelName string) {
	snakePath := basePath + "." + snakeName
	if snake := doc.Get(snakePath); snake.Exists() {
		if !doc.Get(basePath + "." + camelName).Exists() {
			_ = doc.SetRaw(basePath+"."+camelName, snake.Raw)
		}
		_ = doc.Delete(snakePath)
	}
}

// normalizeGeminiGenerationConfigResponseSchema converts generationConfig.responseJsonSchema
// (and snake_case response_json_schema) to generationConfig.responseSchema for Antigravity compatibility.
func normalizeGeminiGenerationConfigResponseSchema(rawJSON []byte) []byte {
	doc := ojson.NewDoc(rawJSON)
	if normalizeGeminiGenerationConfigResponseSchemaDoc(doc) {
		return doc.Bytes()
	}
	return rawJSON
}

func normalizeGeminiGenerationConfigResponseSchemaDoc(doc *ojson.Doc) bool {
	return normalizeGeminiGenerationConfigResponseSchemaDocAt(doc, "request.")
}

func normalizeGeminiGenerationConfigResponseSchemaDocAt(doc *ojson.Doc, prefix string) bool {
	if doc == nil {
		return false
	}
	changed := false
	for _, container := range []string{prefix + "generationConfig", prefix + "generation_config"} {
		if !doc.Get(container).Exists() {
			continue
		}
		for _, schemaKey := range []string{"responseJsonSchema", "response_json_schema"} {
			oldPath := container + "." + schemaKey
			if schema := doc.Get(oldPath); schema.Exists() {
				targetPath := container + ".responseSchema"
				if !doc.Get(targetPath).Exists() && !doc.Get(container+".response_schema").Exists() {
					_ = doc.SetRaw(targetPath, schema.Raw)
				}
				_ = doc.Delete(oldPath)
				changed = true
			}
		}
	}
	return changed
}

// geminiContentRolesNeedNormalization reports whether any content role is missing
// or invalid and therefore requires rebuilding the contents array.
func geminiContentRolesNeedNormalization(contents ojson.Result) bool {
	needsNormalization := false
	contents.ForEach(func(_, value ojson.Result) bool {
		role := value.Get("role").String()
		if role != "user" && role != "model" {
			needsNormalization = true
			return false
		}
		return true
	})
	return needsNormalization
}

func removeEmptyGeminiFunctionTools(rawJSON []byte) []byte {
	doc := ojson.NewDoc(rawJSON)
	if removeEmptyGeminiFunctionToolsDoc(doc) {
		return doc.Bytes()
	}
	return rawJSON
}

func removeEmptyGeminiFunctionToolsDoc(doc *ojson.Doc) bool {
	return removeEmptyGeminiFunctionToolsDocAt(doc, "request.")
}

func removeEmptyGeminiFunctionToolsDocAt(doc *ojson.Doc, prefix string) bool {
	if doc == nil {
		return false
	}
	toolsPath := prefix + "tools"
	tools := doc.Get(toolsPath)
	if tools.IsArray() && len(tools.Array()) == 0 {
		_ = doc.Delete(toolsPath)
		return true
	}
	changed := false
	var cleanedTools [][]byte
	for _, tool := range tools.Array() {
		toolJSON := []byte(tool.Raw)
		if tool.IsObject() {
			var toolDoc *ojson.Doc
			for _, key := range []string{"functionDeclarations", "function_declarations"} {
				if declarations := tool.Get(key); declarations.IsArray() && len(declarations.Array()) == 0 {
					if toolDoc == nil {
						toolDoc = ojson.NewDoc(toolJSON)
					}
					_ = toolDoc.Delete(key)
					changed = true
				}
			}
			if toolDoc != nil {
				toolJSON = toolDoc.Bytes()
			}
			if len(util.ParseGJSONBytesNoCopy(toolJSON).Map()) == 0 {
				changed = true
				continue
			}
		}
		cleanedTools = append(cleanedTools, toolJSON)
	}
	if !changed {
		return false
	}
	if len(cleanedTools) == 0 {
		_ = doc.Delete(toolsPath)
		return true
	}
	_ = doc.SetRawBytes(toolsPath, translatorcommon.JoinRawArray(cleanedTools))
	return true
}

func removeEmptyGeminiSystemInstructionParts(rawJSON []byte) []byte {
	return signature.SanitizeGeminiSystemInstruction(rawJSON, "request.contents")
}

func removeEmptyGeminiSystemInstructionPartsDoc(doc *ojson.Doc) {
	signature.SanitizeGeminiSystemInstructionDoc(doc, "request.contents")
}

// geminiFunctionNameFields lists the part fields that can carry a function name.
var geminiFunctionNameFields = []string{"functionCall", "functionResponse", "function_call", "function_response"}

// geminiFunctionNamesNeedRewrite reports whether any part carries a function name
// that must be remapped or coerced to a string.
func geminiFunctionNamesNeedRewrite(contents ojson.Result, functionNameMap map[string]string) bool {
	needsRewrite := false
	contents.ForEach(func(_, content ojson.Result) bool {
		content.Get("parts").ForEach(func(_, part ojson.Result) bool {
			for _, field := range geminiFunctionNameFields {
				nameResult := part.Get(field + ".name")
				name := nameResult.String()
				if name == "" {
					continue
				}
				if nameResult.Type == ojson.String && util.MapSanitizedFunctionName(functionNameMap, name) == name {
					continue
				}
				needsRewrite = true
				return false
			}
			return true
		})
		return !needsRewrite
	})
	return needsRewrite
}

func rewriteGeminiFunctionNames(rawJSON []byte, functionNameMap map[string]string) []byte {
	doc := ojson.NewDoc(rawJSON)
	if rewriteGeminiFunctionNamesDoc(doc, functionNameMap) {
		return doc.Bytes()
	}
	return rawJSON
}

func rewriteGeminiFunctionNamesDoc(doc *ojson.Doc, functionNameMap map[string]string) bool {
	return rewriteGeminiFunctionNamesDocAt(doc, "request.", functionNameMap)
}

func rewriteGeminiFunctionNamesDocAt(doc *ojson.Doc, prefix string, functionNameMap map[string]string) bool {
	if doc == nil {
		return false
	}
	changed := false
	contentsPath := prefix + "contents"
	contents := doc.Get(contentsPath)
	canBatchContents := contents.IsArray()
	if canBatchContents {
		contents.ForEach(func(_, content ojson.Result) bool {
			parts := content.Get("parts")
			if parts.Exists() && !parts.IsArray() {
				canBatchContents = false
				return false
			}
			return true
		})
	}
	// Rebuilding the contents array copies every content and part, so only pay for
	// it once a name actually needs rewriting.
	if canBatchContents && geminiFunctionNamesNeedRewrite(contents, functionNameMap) {
		contentItems := translatorcommon.NewRawArrayItems(contents.Get("#").Int())
		contents.ForEach(func(_, content ojson.Result) bool {
			contentJSON := []byte(content.Raw)
			partsChanged := false
			partItems := make([][]byte, 0, 4)
			content.Get("parts").ForEach(func(_, part ojson.Result) bool {
				var partDoc *ojson.Doc
				for _, field := range geminiFunctionNameFields {
					nameResult := part.Get(field + ".name")
					name := nameResult.String()
					if name == "" {
						continue
					}
					mappedName := util.MapSanitizedFunctionName(functionNameMap, name)
					if nameResult.Type == ojson.String && mappedName == name {
						continue
					}
					if partDoc == nil {
						partDoc = ojson.NewDocString(part.Raw)
					}
					_ = partDoc.Set(field+".name", mappedName)
					partsChanged = true
				}
				if partDoc != nil {
					partItems = append(partItems, partDoc.Bytes())
				} else {
					partItems = append(partItems, []byte(part.Raw))
				}
				return true
			})
			if partsChanged {
				contentJSON, _ = ojson.SetRawBytes(contentJSON, "parts", translatorcommon.JoinRawArray(partItems))
			}
			contentItems = append(contentItems, contentJSON)
			return true
		})
		_ = doc.SetRawBytes(contentsPath, translatorcommon.JoinRawArray(contentItems))
		changed = true
	} else if !canBatchContents {
		for contentIndex, content := range contents.Array() {
			for partIndex, part := range content.Get("parts").Array() {
				for _, field := range geminiFunctionNameFields {
					nameResult := part.Get(field + ".name")
					name := nameResult.String()
					if name == "" {
						continue
					}
					mappedName := util.MapSanitizedFunctionName(functionNameMap, name)
					if nameResult.Type == ojson.String && mappedName == name {
						continue
					}
					path := fmt.Sprintf("%s.%d.parts.%d.%s.name", contentsPath, contentIndex, partIndex, field)
					_ = doc.Set(path, mappedName)
					changed = true
				}
			}
		}
	}

	for _, allowedPath := range []string{
		prefix + "toolConfig.functionCallingConfig.allowedFunctionNames",
		prefix + "tool_config.function_calling_config.allowed_function_names",
	} {
		allowedNames := doc.Get(allowedPath)
		if allowedNames.IsArray() {
			namesChanged := false
			nameItems := make([][]byte, 0, 4)
			allowedNames.ForEach(func(_, name ojson.Result) bool {
				mappedName := util.MapSanitizedFunctionName(functionNameMap, name.String())
				namesChanged = namesChanged || name.Type != ojson.String || mappedName != name.String()
				mappedNameJSON, _ := json.Marshal(mappedName)
				nameItems = append(nameItems, mappedNameJSON)
				return true
			})
			if namesChanged {
				_ = doc.SetRawBytes(allowedPath, translatorcommon.JoinRawArray(nameItems))
				changed = true
			}
		} else {
			for index, name := range allowedNames.Array() {
				mappedName := util.MapSanitizedFunctionName(functionNameMap, name.String())
				if name.Type == ojson.String && mappedName == name.String() {
					continue
				}
				path := fmt.Sprintf("%s.%d", allowedPath, index)
				_ = doc.Set(path, mappedName)
				changed = true
			}
		}
	}
	return changed
}

func SanitizeAntigravityClaudeGeminiRequestSignatures(modelName string, rawJSON []byte) []byte {
	rawJSON = signature.SanitizeGeminiSystemInstruction(rawJSON, "request.contents")
	doc := ojson.NewDoc(rawJSON)
	if SanitizeAntigravityClaudeGeminiRequestSignaturesDoc(modelName, doc) {
		return doc.Bytes()
	}
	return rawJSON
}

func SanitizeAntigravityClaudeGeminiRequestSignaturesDoc(modelName string, doc *ojson.Doc) bool {
	return SanitizeAntigravityClaudeGeminiRequestSignaturesDocAt(modelName, doc, "request.")
}

func SanitizeAntigravityClaudeGeminiRequestSignaturesDocAt(modelName string, doc *ojson.Doc, prefix string) bool {
	if doc == nil {
		return false
	}
	contentsPath := prefix + "contents"
	signature.SanitizeGeminiSystemInstructionDoc(doc, contentsPath)
	contents := doc.Get(contentsPath)
	if !contents.IsArray() {
		return false
	}

	contentsArray := contents.Array()
	changed := false
	droppedModelSinceLastKept := false
	hasDroppedModelBoundary := false
	rewrittenContents := make([][]byte, 0, len(contentsArray))
	mergeBefore := make([]bool, 0, len(contentsArray))
	appendKeptContent := func(raw []byte) {
		rewrittenContents = append(rewrittenContents, raw)
		mergeBefore = append(mergeBefore, droppedModelSinceLastKept)
		if droppedModelSinceLastKept {
			hasDroppedModelBoundary = true
			droppedModelSinceLastKept = false
		}
	}

	for contentIndex, content := range contentsArray {
		parts := content.Get("parts")
		if !parts.IsArray() {
			appendKeptContent([]byte(content.Raw))
			continue
		}

		isModelTurn := content.Get("role").String() == "model"
		partsArray := parts.Array()
		contentChanged := false
		rewrittenParts := make([][]byte, 0, len(partsArray))

		for partIndex, partResult := range partsArray {
			var part map[string]any
			decoder := json.NewDecoder(strings.NewReader(partResult.Raw))
			decoder.UseNumber()
			if err := decoder.Decode(&part); err != nil {
				rewrittenParts = append(rewrittenParts, []byte(partResult.Raw))
				continue
			}

			rawSignature, hasStringSignature := antigravityClaudeGeminiPartThoughtSignature(part)
			rawSigScan := scanAntigravityClaudeGeminiPartThoughtSignatureKeysInRaw(partResult.Raw)
			hasSignatureKey := hasStringSignature || antigravityClaudeGeminiPartHasThoughtSignatureKey(part) || rawSigScan.hasAny()

			if hasFunctionResponsePart(part) {
				if hasSignatureKey {
					changed = true
					contentChanged = true
					deleteAntigravityClaudeGeminiPartThoughtSignatureFields(part)
					logAntigravityClaudeGeminiSignatureSanitize(modelName, "drop_signature", "functionResponse parts cannot replay Claude thinking signatures", contentIndex, partIndex, rawSignature)
					partBytes, _ := json.Marshal(part)
					rewrittenParts = append(rewrittenParts, partBytes)
				} else {
					rewrittenParts = append(rewrittenParts, []byte(partResult.Raw))
				}
				continue
			}

			if !isModelTurn {
				if hasSignatureKey {
					changed = true
					contentChanged = true
					deleteAntigravityClaudeGeminiPartThoughtSignatureFields(part)
					logAntigravityClaudeGeminiSignatureSanitize(modelName, "drop_signature", "non-model parts cannot replay Claude thinking signatures", contentIndex, partIndex, rawSignature)
					partBytes, _ := json.Marshal(part)
					rewrittenParts = append(rewrittenParts, partBytes)
				} else {
					rewrittenParts = append(rewrittenParts, []byte(partResult.Raw))
				}
				continue
			}

			if part["thought"] == true {
				normalized, compatible := signature.CompatibleAntigravityClaudeThinkingSignature(rawSignature)
				if !compatible {
					changed = true
					contentChanged = true
					logAntigravityClaudeGeminiSignatureSanitize(modelName, "drop_thinking_block", "missing_or_incompatible_signature", contentIndex, partIndex, rawSignature)
					continue
				}
				text, _ := part["text"].(string)
				if strings.TrimSpace(text) == "" {
					changed = true
					contentChanged = true
					logAntigravityClaudeGeminiSignatureSanitize(modelName, "drop_thinking_block", "empty_thinking_text", contentIndex, partIndex, rawSignature)
					continue
				}
				canonicalVal, hasCanonicalString := stringAtPath(part, "thoughtSignature")
				hadNonCanonical := rawSigScan.hasNonCanonical ||
					rawSigScan.canonicalCount != 1 ||
					!hasCanonicalString ||
					canonicalVal != normalized
				if normalized != rawSignature || hadNonCanonical {
					changed = true
					contentChanged = true
					logAntigravityClaudeGeminiSignatureSanitize(modelName, "normalize_signature", "compatible_claude_signature", contentIndex, partIndex, rawSignature)
					deleteAntigravityClaudeGeminiPartThoughtSignatureFields(part)
					part["thoughtSignature"] = normalized
					partBytes, _ := json.Marshal(part)
					rewrittenParts = append(rewrittenParts, partBytes)
				} else {
					rewrittenParts = append(rewrittenParts, []byte(partResult.Raw))
				}
				continue
			}

			if hasSignatureKey {
				changed = true
				contentChanged = true
				deleteAntigravityClaudeGeminiPartThoughtSignatureFields(part)
				logAntigravityClaudeGeminiSignatureSanitize(modelName, "drop_signature", "non-thinking parts should not carry Claude thinking signatures", contentIndex, partIndex, rawSignature)
				partBytes, _ := json.Marshal(part)
				rewrittenParts = append(rewrittenParts, partBytes)
			} else {
				rewrittenParts = append(rewrittenParts, []byte(partResult.Raw))
			}
		}

		if len(rewrittenParts) == 0 {
			changed = true
			if isModelTurn || antigravityClaudeContentRole(content) == "model" {
				droppedModelSinceLastKept = true
			}
			continue
		}
		if contentChanged || len(rewrittenParts) != len(partsArray) {
			contentBytes := []byte(content.Raw)
			contentBytes, _ = ojson.SetRawBytes(contentBytes, "parts", translatorcommon.JoinRawArray(rewrittenParts))
			appendKeptContent(contentBytes)
		} else {
			appendKeptContent([]byte(content.Raw))
		}
	}

	if !changed {
		return false
	}
	if hasDroppedModelBoundary {
		rewrittenContents = mergeAdjacentAntigravityClaudeUserContents(rewrittenContents, mergeBefore)
	}
	return doc.SetRawBytes(contentsPath, translatorcommon.JoinRawArray(rewrittenContents)) == nil
}

func antigravityClaudeContentRole(content ojson.Result) string {
	if !content.IsObject() {
		return ""
	}
	role := ""
	content.ForEach(func(key, val ojson.Result) bool {
		if key.Str == "role" {
			if val.Type == ojson.String {
				role = strings.ToLower(strings.TrimSpace(val.String()))
			} else {
				role = ""
			}
		}
		return true
	})
	return role
}

func antigravityClaudeContentLastParts(content ojson.Result) (parts ojson.Result, count int) {
	if !content.IsObject() {
		return ojson.Result{}, 0
	}
	content.ForEach(func(key, val ojson.Result) bool {
		if key.Str == "parts" {
			count++
			parts = val
		}
		return true
	})
	return parts, count
}

func deleteAllAntigravityKeyOccurrencesDoc(doc *ojson.Doc, path string) {
	if doc == nil || path == "" {
		return
	}
	for doc.Get(path).Exists() {
		beforeLen := doc.Len()
		if errDel := doc.Delete(path); errDel != nil || doc.Len() >= beforeLen {
			break
		}
	}
}

func isRecognizableAntigravityGeminiPartObject(part ojson.Result) bool {
	if !part.IsObject() {
		return false
	}
	recognized := false
	part.ForEach(func(key, val ojson.Result) bool {
		switch key.Str {
		case "text":
			if val.Type == ojson.String {
				recognized = true
				return false
			}
		case "inlineData", "inline_data",
			"fileData", "file_data",
			"functionCall", "function_call",
			"functionResponse", "function_response",
			"executableCode", "executable_code",
			"codeExecutionResult", "code_execution_result",
			"videoMetadata", "video_metadata":
			if val.IsObject() {
				recognized = true
				return false
			}
		}
		return true
	})
	return recognized
}

func extractAntigravityClaudeUserTurnParts(content ojson.Result) (parts [][]byte, partsCount int, partsIsArr bool, mergeable bool) {
	lastParts, count := antigravityClaudeContentLastParts(content)
	if count == 0 || lastParts.Type == ojson.Null {
		return nil, count, false, true
	}
	if lastParts.IsArray() {
		var extracted [][]byte
		lastParts.ForEach(func(_, part ojson.Result) bool {
			if raw := strings.TrimSpace(part.Raw); raw != "" {
				extracted = append(extracted, []byte(raw))
			}
			return true
		})
		return extracted, count, true, true
	}
	if isRecognizableAntigravityGeminiPartObject(lastParts) {
		if raw := strings.TrimSpace(lastParts.Raw); raw != "" {
			return [][]byte{[]byte(raw)}, count, false, true
		}
	}
	return nil, count, false, false
}

// mergeAdjacentAntigravityClaudeUserContents merges consecutive user turns only
// across boundaries where an intervening emptied model turn was dropped
// (mergeBefore[k] == true), preserving original part order and leaving
// pre-existing user boundaries or non-losslessly-mergeable turns untouched.
func mergeAdjacentAntigravityClaudeUserContents(contents [][]byte, mergeBefore []bool) [][]byte {
	n := len(contents)
	if n < 2 || len(mergeBefore) != n {
		return contents
	}

	type parsedUserTurn struct {
		isMergeableUser bool
		parts           [][]byte
		partsCount      int
		partsIsArr      bool
	}
	turns := make([]parsedUserTurn, n)
	hasMergeableBoundary := false
	for i, raw := range contents {
		parsed := util.ParseGJSONBytesNoCopy(raw)
		if antigravityClaudeContentRole(parsed) == "user" {
			parts, partsCount, partsIsArr, mergeable := extractAntigravityClaudeUserTurnParts(parsed)
			if mergeable {
				turns[i] = parsedUserTurn{
					isMergeableUser: true,
					parts:           parts,
					partsCount:      partsCount,
					partsIsArr:      partsIsArr,
				}
				if i > 0 && mergeBefore[i] && turns[i-1].isMergeableUser {
					hasMergeableBoundary = true
				}
			}
		}
	}
	if !hasMergeableBoundary {
		return contents
	}

	merged := make([][]byte, 0, n)
	for i := 0; i < n; {
		if !turns[i].isMergeableUser {
			merged = append(merged, contents[i])
			i++
			continue
		}
		j := i + 1
		for j < n && turns[j].isMergeableUser && mergeBefore[j] {
			j++
		}
		if j-i < 2 {
			merged = append(merged, contents[i])
			i = j
			continue
		}

		totalParts := 0
		for k := i; k < j; k++ {
			totalParts += len(turns[k].parts)
		}
		combinedParts := make([][]byte, 0, totalParts)
		for k := i; k < j; k++ {
			combinedParts = append(combinedParts, turns[k].parts...)
		}

		if turns[i].partsIsArr || len(combinedParts) > 0 {
			turnDoc := ojson.NewDoc(contents[i])
			if turns[i].partsCount > 1 || !turns[i].partsIsArr {
				deleteAllAntigravityKeyOccurrencesDoc(turnDoc, "parts")
			}
			if errSet := turnDoc.SetRawBytes("parts", translatorcommon.JoinRawArray(combinedParts)); errSet == nil {
				merged = append(merged, turnDoc.Bytes())
			} else {
				merged = append(merged, contents[i:j]...)
			}
		} else {
			merged = append(merged, contents[i])
		}
		i = j
	}
	return merged
}

var antigravityClaudeGeminiThoughtSignaturePaths = [][]string{
	{"thoughtSignature"},
	{"thought_signature"},
	{"functionCall", "thoughtSignature"},
	{"functionCall", "thought_signature"},
	{"function_call", "thoughtSignature"},
	{"function_call", "thought_signature"},
	{"functionResponse", "thoughtSignature"},
	{"functionResponse", "thought_signature"},
	{"function_response", "thoughtSignature"},
	{"function_response", "thought_signature"},
	{"extra_content", "google", "thought_signature"},
	{"extra_content", "google", "thoughtSignature"},
}

type antigravityClaudeGeminiRawSignatureScan struct {
	canonicalCount  int
	hasNonCanonical bool
}

func (s antigravityClaudeGeminiRawSignatureScan) hasAny() bool {
	return s.canonicalCount > 0 || s.hasNonCanonical
}

type antigravityRawJSONFrame struct {
	isObject  bool
	expectKey bool
	key       string
}

func matchAntigravityClaudeGeminiSignatureStack(stack []antigravityRawJSONFrame) (bool, bool) {
	for _, frame := range stack {
		if !frame.isObject {
			return false, false
		}
	}
	for pathIdx, path := range antigravityClaudeGeminiThoughtSignaturePaths {
		if len(path) != len(stack) {
			continue
		}
		matched := true
		for i, key := range path {
			if stack[i].key != key {
				matched = false
				break
			}
		}
		if matched {
			return pathIdx == 0, pathIdx > 0
		}
	}
	return false, false
}

func scanAntigravityClaudeGeminiPartThoughtSignatureKeysInRaw(raw string) antigravityClaudeGeminiRawSignatureScan {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var stack []antigravityRawJSONFrame
	var scan antigravityClaudeGeminiRawSignatureScan

	for {
		t, errTok := dec.Token()
		if errTok != nil {
			break
		}

		switch v := t.(type) {
		case json.Delim:
			switch v {
			case '{':
				stack = append(stack, antigravityRawJSONFrame{isObject: true, expectKey: true})
			case '[':
				stack = append(stack, antigravityRawJSONFrame{isObject: false})
			case '}', ']':
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
				if len(stack) > 0 && stack[len(stack)-1].isObject {
					stack[len(stack)-1].expectKey = true
					stack[len(stack)-1].key = ""
				}
			}
		case string:
			if len(stack) > 0 && stack[len(stack)-1].isObject {
				if stack[len(stack)-1].expectKey {
					stack[len(stack)-1].key = v
					stack[len(stack)-1].expectKey = false
					if isCanonical, isNonCanonical := matchAntigravityClaudeGeminiSignatureStack(stack); isCanonical {
						scan.canonicalCount++
					} else if isNonCanonical {
						scan.hasNonCanonical = true
					}
				} else {
					stack[len(stack)-1].expectKey = true
					stack[len(stack)-1].key = ""
				}
			}
		default:
			if len(stack) > 0 && stack[len(stack)-1].isObject {
				stack[len(stack)-1].expectKey = true
				stack[len(stack)-1].key = ""
			}
		}
	}
	return scan
}

func antigravityClaudeGeminiPartHasThoughtSignatureKey(part map[string]any) bool {
	for _, path := range antigravityClaudeGeminiThoughtSignaturePaths {
		if hasKeyAtPath(part, path...) {
			return true
		}
	}
	return false
}

func hasKeyAtPath(value map[string]any, path ...string) bool {
	var current any = value
	for _, key := range path {
		m, ok := current.(map[string]any)
		if !ok {
			return false
		}
		if _, exists := m[key]; !exists {
			return false
		}
		current = m[key]
	}
	return true
}

func antigravityClaudeGeminiPartThoughtSignature(part map[string]any) (string, bool) {
	fallback := ""
	hasFallback := false
	for _, path := range antigravityClaudeGeminiThoughtSignaturePaths {
		if value, ok := stringAtPath(part, path...); ok {
			if strings.TrimSpace(value) != "" {
				return value, true
			}
			if !hasFallback {
				fallback = value
				hasFallback = true
			}
		}
	}
	return fallback, hasFallback
}

func deleteAntigravityClaudeGeminiPartThoughtSignatureFields(part map[string]any) {
	for _, path := range antigravityClaudeGeminiThoughtSignaturePaths {
		deleteAtPath(part, path...)
	}
	pruneEmptyExtraContentGoogle(part)
}

func pruneEmptyExtraContentGoogle(part map[string]any) {
	extraContent, ok := part["extra_content"].(map[string]any)
	if !ok {
		return
	}
	if google, okGoogle := extraContent["google"].(map[string]any); okGoogle && len(google) == 0 {
		delete(extraContent, "google")
	}
	if len(extraContent) == 0 {
		delete(part, "extra_content")
	}
}

func hasFunctionResponsePart(part map[string]any) bool {
	if _, ok := part["functionResponse"]; ok {
		return true
	}
	_, ok := part["function_response"]
	return ok
}

func stringAtPath(value map[string]any, path ...string) (string, bool) {
	var current any = value
	for _, key := range path {
		m, ok := current.(map[string]any)
		if !ok {
			return "", false
		}
		current, ok = m[key]
		if !ok {
			return "", false
		}
	}
	s, ok := current.(string)
	return s, ok
}

func deleteAtPath(value map[string]any, path ...string) {
	if len(path) == 0 {
		return
	}
	current := value
	for _, key := range path[:len(path)-1] {
		next, ok := current[key].(map[string]any)
		if !ok {
			return
		}
		current = next
	}
	delete(current, path[len(path)-1])
}

func logAntigravityClaudeGeminiSignatureSanitize(modelName, action, reason string, contentIndex, partIndex int, rawSignature string) {
	fields := log.Fields{
		"component":         "signature_sanitizer",
		"translator":        "antigravity_gemini",
		"target_provider":   string(signature.SignatureProviderClaude),
		"action":            action,
		"reason":            reason,
		"model":             modelName,
		"content_index":     contentIndex,
		"part_index":        partIndex,
		"has_signature":     strings.TrimSpace(rawSignature) != "",
		"signature_length":  len(strings.TrimSpace(rawSignature)),
		"detected_provider": string(signature.DetectSignatureProviderForBlock(rawSignature, signature.SignatureBlockKindClaudeThinking)),
	}
	log.WithFields(fields).Debug("antigravity gemini translator: sanitized Claude target thoughtSignature before upstream")
}

// FunctionCallGroup represents a group of function calls and their responses
type FunctionCallGroup struct {
	ResponsesNeeded int
	CallIDs         []string // ordered function call IDs for matching responses when extras exist
	CallNames       []string // ordered function call names for backfilling empty response names
}

func selectGroupResponses(collected []ojson.Result, group *FunctionCallGroup) ([]ojson.Result, []ojson.Result) {
	needed := group.ResponsesNeeded
	if len(collected) <= needed {
		return collected, nil
	}

	hasCallID := false
	for _, id := range group.CallIDs {
		if id != "" {
			hasCallID = true
			break
		}
	}
	if !hasCallID {
		return collected[:needed], collected[needed:]
	}

	// Single O(M) pass over collected responses to index id and name once per part.
	byID := make(map[string][]int, len(collected))
	byName := make(map[string][]int, len(collected))
	var emptyNameIdxs []int
	for idx, resp := range collected {
		funcResp := translatorcommon.GeminiPartFunctionResponse(resp)
		if id := funcResp.Get("id").String(); id != "" {
			byID[id] = append(byID[id], idx)
		}
		if name := funcResp.Get("name").String(); name != "" {
			byName[name] = append(byName[name], idx)
		} else {
			emptyNameIdxs = append(emptyNameIdxs, idx)
		}
	}

	used := make([]bool, len(collected))
	selected := make([]ojson.Result, needed)
	matchedSlot := make([]bool, needed)
	popUnused := func(queue []int) (int, []int, bool) {
		for len(queue) > 0 {
			idx := queue[0]
			queue = queue[1:]
			if !used[idx] {
				return idx, queue, true
			}
		}
		return 0, queue, false
	}

	for slot := 0; slot < needed; slot++ {
		if slot >= len(group.CallIDs) || group.CallIDs[slot] == "" {
			continue
		}
		callID := group.CallIDs[slot]
		if idx, rest, ok := popUnused(byID[callID]); ok {
			byID[callID] = rest
			used[idx] = true
			selected[slot] = collected[idx]
			matchedSlot[slot] = true
		} else {
			delete(byID, callID)
		}
	}

	for slot := 0; slot < needed; slot++ {
		if matchedSlot[slot] || slot >= len(group.CallNames) || group.CallNames[slot] == "" {
			continue
		}
		callName := group.CallNames[slot]
		if idx, rest, ok := popUnused(byName[callName]); ok {
			byName[callName] = rest
			used[idx] = true
			selected[slot] = collected[idx]
			matchedSlot[slot] = true
			continue
		}
		delete(byName, callName)
		if idx, rest, ok := popUnused(emptyNameIdxs); ok {
			emptyNameIdxs = rest
			used[idx] = true
			selected[slot] = collected[idx]
			matchedSlot[slot] = true
		} else {
			emptyNameIdxs = nil
		}
	}

	freeCursor := 0
	for slot := 0; slot < needed; slot++ {
		if matchedSlot[slot] {
			continue
		}
		for freeCursor < len(collected) && used[freeCursor] {
			freeCursor++
		}
		if freeCursor < len(collected) {
			used[freeCursor] = true
			selected[slot] = collected[freeCursor]
			matchedSlot[slot] = true
			freeCursor++
		}
	}

	remaining := make([]ojson.Result, 0, len(collected)-needed)
	for idx, resp := range collected {
		if !used[idx] {
			remaining = append(remaining, resp)
		}
	}
	return selected, remaining
}

func normalizeAntigravityInlineDataPart(part ojson.Result) ([]byte, bool) {
	if !part.IsObject() {
		return nil, false
	}
	inline := part.Get("inlineData")
	if !inline.IsObject() {
		inline = part.Get("inline_data")
	}
	if !inline.IsObject() {
		return nil, false
	}
	data := inline.Get("data").String()
	if data == "" {
		return nil, false
	}
	mimeType := antigravityMediaMIMEType(inline)
	if ValidateAntigravityMediaMIMEType(mimeType) != nil {
		return nil, false
	}
	return AntigravityInlineDataPart(mimeType, data), true
}

func functionResponseFieldKey(part ojson.Result) string {
	if !part.IsObject() {
		return ""
	}
	if part.Get("functionResponse").IsObject() {
		return "functionResponse"
	}
	if part.Get("function_response").IsObject() {
		return "function_response"
	}
	return ""
}

func attachInlineDataToFunctionResponse(response ojson.Result, images [][]byte) ojson.Result {
	if len(images) == 0 {
		return response
	}
	key := functionResponseFieldKey(response)
	if key == "" {
		key = "functionResponse"
	}
	targetDoc := ojson.NewDocString(response.Raw)
	for _, img := range images {
		_ = targetDoc.SetRawBytes(key+".parts.-1", img)
	}
	return util.ParseGJSONBytesNoCopy(targetDoc.Bytes())
}

// collectFunctionResponsesWithSiblingInlineData keeps functionResponse parts and
// moves sibling inline_data/inlineData onto the nearest preceding functionResponse.
// Leading images before the first functionResponse attach to that first response.
// Parts not associated with a function response are returned separately for preservation.
func collectFunctionResponsesWithSiblingInlineData(parts ojson.Result) ([]ojson.Result, [][]byte) {
	responses := make([]ojson.Result, 0)
	otherParts := make([][]byte, 0)
	leadingImages := make([][]byte, 0)
	current := -1
	parts.ForEach(func(_, part ojson.Result) bool {
		if translatorcommon.GeminiPartFunctionResponse(part).Exists() {
			responses = append(responses, part)
			current = len(responses) - 1
			if len(leadingImages) > 0 {
				responses[current] = attachInlineDataToFunctionResponse(responses[current], leadingImages)
				leadingImages = nil
			}
			return true
		}
		imagePart, ok := normalizeAntigravityInlineDataPart(part)
		if !ok {
			otherParts = append(otherParts, []byte(part.Raw))
			return true
		}
		if current >= 0 {
			responses[current] = attachInlineDataToFunctionResponse(responses[current], [][]byte{imagePart})
			return true
		}
		leadingImages = append(leadingImages, imagePart)
		return true
	})
	return responses, otherParts
}

// parseFunctionResponseRaw attempts to normalize a function response part into a JSON object string.
// Falls back to a minimal "functionResponse" object when parsing fails.
// fallbackName is used when the response's own name is empty.
func parseFunctionResponseRaw(response ojson.Result, fallbackName string) string {
	if response.IsObject() && ojson.Valid(response.Raw) {
		raw := response.Raw
		key := functionResponseFieldKey(response)
		if key == "" {
			key = "functionResponse"
		}
		name := response.Get(key + ".name").String()
		if strings.TrimSpace(name) == "" && fallbackName != "" {
			frDoc := ojson.NewDocString(raw)
			_ = frDoc.Set(key+".name", fallbackName)
			raw = frDoc.String()
		}
		return raw
	}

	log.Debugf("parse function response failed, using fallback")
	funcResp := translatorcommon.GeminiPartFunctionResponse(response)
	if funcResp.Exists() {
		frDoc := ojson.NewDoc([]byte(`{"functionResponse":{"name":"","response":{"result":""}}}`))
		name := funcResp.Get("name").String()
		if strings.TrimSpace(name) == "" {
			name = fallbackName
		}
		_ = frDoc.Set("functionResponse.name", name)
		_ = frDoc.Set("functionResponse.response.result", funcResp.Get("response").String())
		if id := funcResp.Get("id").String(); id != "" {
			_ = frDoc.Set("functionResponse.id", id)
		}
		return frDoc.String()
	}

	useName := fallbackName
	if useName == "" {
		useName = "unknown"
	}
	frDoc := ojson.NewDoc([]byte(`{"functionResponse":{"name":"","response":{"result":""}}}`))
	_ = frDoc.Set("functionResponse.name", useName)
	_ = frDoc.Set("functionResponse.response.result", response.String())
	return frDoc.String()
}

// fixCLIToolResponse performs sophisticated tool response format conversion and grouping.
// This function transforms the CLI tool response format by intelligently grouping function calls
// with their corresponding responses, ensuring proper conversation flow and API compatibility.
// It converts from a linear format (1.json) to a grouped format (2.json) where function calls
// and their responses are properly associated and structured.
//
// Parameters:
//   - input: The input JSON string to be processed
//
// Returns:
//   - string: The processed JSON string with grouped function calls and responses
//   - error: An error if the processing fails
func fixCLIToolResponse(input []byte) ([]byte, error) {
	doc := ojson.NewDoc(input)
	changed, err := fixCLIToolResponseDoc(doc)
	if err != nil || !changed {
		return input, err
	}
	return doc.Bytes(), nil
}

func fixCLIToolResponseDoc(doc *ojson.Doc) (bool, error) {
	return fixCLIToolResponseDocAt(doc, "request.")
}

func fixCLIToolResponseDocAt(doc *ojson.Doc, prefix string) (bool, error) {
	if doc == nil {
		return false, fmt.Errorf("contents not found in input")
	}

	// Extract the contents array which contains the conversation messages
	contentsPath := prefix + "contents"
	contents := doc.Get(contentsPath)
	if !contents.Exists() {
		return false, fmt.Errorf("contents not found in input")
	}

	needsGrouping := false
	allContentsAreObjects := true
	contents.ForEach(func(_, content ojson.Result) bool {
		if !content.IsObject() {
			allContentsAreObjects = false
			return true
		}
		if translatorcommon.GeminiPartsHaveFunctionResponse(content.Get("parts")) {
			needsGrouping = true
		}
		return !needsGrouping
	})
	if contents.IsArray() && allContentsAreObjects && !needsGrouping {
		return false, nil
	}

	// Initialize data structures for processing and grouping
	contentItems := translatorcommon.NewRawArrayItems(contents.Get("#").Int())
	var pendingGroups []*FunctionCallGroup // Groups awaiting completion with responses
	var collectedResponses []ojson.Result  // Standalone responses to be matched
	var deferredOtherContents [][]byte
	flushDeferredOtherContents := func() {
		contentItems = append(contentItems, deferredOtherContents...)
		deferredOtherContents = nil
	}
	appendFunctionResponses := func(responses []ojson.Result, group *FunctionCallGroup) {
		var callNameByID map[string]string
		for idx, id := range group.CallIDs {
			if id == "" || idx >= len(group.CallNames) {
				continue
			}
			if callNameByID == nil {
				callNameByID = make(map[string]string, len(group.CallIDs))
			}
			if _, exists := callNameByID[id]; !exists {
				callNameByID[id] = group.CallNames[idx]
			}
		}
		partItems := make([][]byte, 0, len(responses))
		for responseIndex, response := range responses {
			fallbackName := ""
			if callNameByID != nil {
				if id := translatorcommon.GeminiPartFunctionResponse(response).Get("id").String(); id != "" {
					fallbackName = callNameByID[id]
				}
			}
			if fallbackName == "" && responseIndex < len(group.CallNames) {
				fallbackName = group.CallNames[responseIndex]
			}
			partRaw := parseFunctionResponseRaw(response, fallbackName)
			if partRaw != "" {
				partItems = append(partItems, []byte(partRaw))
			}
		}
		if len(partItems) > 0 {
			functionResponseContent := []byte(`{"parts":[],"role":"function"}`)
			functionResponseContent, _ = ojson.SetRawBytes(functionResponseContent, "parts", translatorcommon.JoinRawArray(partItems))
			contentItems = append(contentItems, functionResponseContent)
		}
		if len(pendingGroups) == 0 {
			flushDeferredOtherContents()
		}
	}

	// Process each content object in the conversation
	// This iterates through messages and groups function calls with their responses
	contents.ForEach(func(key, value ojson.Result) bool {
		role := value.Get("role").String()
		parts := value.Get("parts")

		// Collect function responses and attach sibling inlineData to the nearest one.
		responsePartsInThisContent, otherPartsInThisContent := collectFunctionResponsesWithSiblingInlineData(parts)

		// If this content has function responses, collect them
		if len(responsePartsInThisContent) > 0 {
			collectedResponses = append(collectedResponses, responsePartsInThisContent...)

			// Check if pending groups can be satisfied (FIFO: oldest group first)
			for len(pendingGroups) > 0 && len(collectedResponses) >= pendingGroups[0].ResponsesNeeded {
				group := pendingGroups[0]
				pendingGroups = pendingGroups[1:]

				// Take the needed responses for this group
				var groupResponses []ojson.Result
				groupResponses, collectedResponses = selectGroupResponses(collectedResponses, group)

				appendFunctionResponses(groupResponses, group)
			}
			if len(pendingGroups) == 0 {
				// Any remaining responses in this turn have no preceding functionCall group
				// to match and must not leak into subsequent model turns.
				collectedResponses = nil
			}
			if len(otherPartsInThisContent) > 0 && value.IsObject() {
				userContentDoc := ojson.NewDocString(value.Raw)
				if errSetRole := userContentDoc.Set("role", "user"); errSetRole != nil {
					log.Warnf("failed to preserve user role in function response content: %v", errSetRole)
				} else if errSetParts := userContentDoc.SetRawBytes("parts", translatorcommon.JoinRawArray(otherPartsInThisContent)); errSetParts != nil {
					log.Warnf("failed to preserve user parts in function response content: %v", errSetParts)
				} else if len(pendingGroups) > 0 {
					deferredOtherContents = append(deferredOtherContents, userContentDoc.Bytes())
				} else {
					contentItems = append(contentItems, userContentDoc.Bytes())
				}
			}

			return true // Skip adding the original content; responses are merged and other parts preserved.
		}

		// If this is a model turn (or an untagged/non-user turn carrying function calls), create a new group
		if role == "model" || (role != "user" && translatorcommon.GeminiPartsHaveFunctionCall(parts)) {
			var callIDs []string
			var callNames []string
			parts.ForEach(func(_, part ojson.Result) bool {
				if fc := translatorcommon.GeminiPartFunctionCall(part); fc.Exists() {
					callIDs = append(callIDs, fc.Get("id").String())
					callNames = append(callNames, fc.Get("name").String())
				}
				return true
			})

			if len(callNames) > 0 {
				// Add the model content
				if !value.IsObject() {
					log.Warnf("failed to parse model content")
					return true
				}
				contentItems = append(contentItems, []byte(value.Raw))

				// Create a new group for tracking responses
				group := &FunctionCallGroup{
					ResponsesNeeded: len(callNames),
					CallIDs:         callIDs,
					CallNames:       callNames,
				}
				pendingGroups = append(pendingGroups, group)
			} else {
				// Regular model content without function calls
				if !value.IsObject() {
					log.Warnf("failed to parse content")
					return true
				}
				contentItems = append(contentItems, []byte(value.Raw))
			}
		} else {
			// Non-model content (user, etc.)
			if !value.IsObject() {
				log.Warnf("failed to parse content")
				return true
			}
			if len(pendingGroups) > 0 {
				deferredOtherContents = append(deferredOtherContents, []byte(value.Raw))
			} else {
				contentItems = append(contentItems, []byte(value.Raw))
			}
		}

		return true
	})

	// Handle any remaining pending groups with remaining responses
	for _, group := range pendingGroups {
		if len(collectedResponses) >= group.ResponsesNeeded {
			groupResponses, remaining := selectGroupResponses(collectedResponses, group)
			collectedResponses = remaining

			appendFunctionResponses(groupResponses, group)
		}
	}
	flushDeferredOtherContents()

	// Update the document with the new contents
	_ = doc.SetRawBytes(contentsPath, translatorcommon.JoinRawArray(contentItems))
	return true, nil
}

package responses

import (
	"context"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	sigcompat "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	. "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/antigravity/gemini"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	. "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/gemini/openai/responses"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const antigravityWebSearchSystemInstruction = "You are a search engine bot. You will be given a query from a user. Your task is to search the web for relevant information that will help the user. You MUST perform a web search. Do not respond or interact with the user, please respond as if they typed the query into a search bar."

func antigravitySupportsNativeResponsesWebSearch(model string, modelInfo *registry.ModelInfo) bool {
	if modelInfo != nil && modelInfo.NativeCapabilities != nil && modelInfo.NativeCapabilities.WebSearch != nil {
		return *modelInfo.NativeCapabilities.WebSearch
	}
	model = strings.TrimSpace(thinking.ParseSuffix(strings.TrimSpace(model)).ModelName)
	if model == "" {
		return false
	}
	// Read the catalog veto and probe result from the same Antigravity record.
	for _, localInfo := range registry.GetGlobalRegistry().GetAvailableModelsByProvider("antigravity") {
		if localInfo == nil {
			continue
		}
		localModel := strings.TrimSpace(thinking.ParseSuffix(strings.TrimSpace(localInfo.ID)).ModelName)
		if !strings.EqualFold(localModel, model) {
			continue
		}
		if capabilities := localInfo.NativeCapabilities; capabilities != nil && capabilities.WebSearch != nil && !*capabilities.WebSearch {
			return false
		}
		if localInfo.SupportsWebSearch || (modelInfo != nil && modelInfo.SupportsWebSearch) {
			return true
		}
		return registry.AntigravityWebSearchExecutionModel(model) != ""
	}
	if modelInfo != nil && modelInfo.SupportsWebSearch {
		return true
	}
	return registry.AntigravityWebSearchExecutionModel(model) != ""
}

func shouldBuildAntigravityResponsesWebSearchRequest(model string, payload []byte, modelInfo *registry.ModelInfo) bool {
	root := util.ParseGJSONBytesNoCopy(payload)
	return HasOnlyResponsesWebSearchTools(root) &&
		antigravitySupportsNativeResponsesWebSearch(model, modelInfo) &&
		AllowsResponsesWebSearchToolChoice(root)
}

func buildAntigravityResponsesWebSearchRequest(model string, payload []byte, stream bool) ([]byte, error) {
	includedDomains := ExtractResponsesWebSearchAllowedDomains(util.ParseGJSONBytesNoCopy(payload))
	searchModel := registry.AntigravityWebSearchExecutionModel(model)
	if searchModel == "" {
		searchModel = model
	}
	rawJSON, errConvert := ConvertOpenAIResponsesRequestToGemini(searchModel, payload, stream)
	if errConvert != nil {
		return rawJSON, errConvert
	}
	rawJSON = stripAntigravityServerSideToolInvocations(rawJSON)
	rawJSON = rewriteOpenAIResponsesReasoningForAntigravityClaude(searchModel, rawJSON)
	out, errTranslate := ConvertGeminiRequestToAntigravity(searchModel, rawJSON, stream)
	if errTranslate != nil {
		return out, errTranslate
	}
	outDoc := ojson.NewDoc(out)
	_ = outDoc.Set("requestType", "web_search")
	ensureAntigravityResponsesWebSearchToolDoc(outDoc, out, includedDomains)
	ensureAntigravityResponsesWebSearchSystemInstructionDoc(outDoc, out)
	NormalizeAntigravityRequestDoc(outDoc)
	return enableAntigravityResponsesThinkingSummary(payload, outDoc.Bytes()), nil
}

func ensureAntigravityResponsesWebSearchToolDoc(doc *ojson.Doc, payload []byte, includedDomains []string) {
	googleSearchTool := []byte(`{"googleSearch":{"enhancedContent":{"imageSearch":{"maxResultCount":5}}}}`)
	if len(includedDomains) > 0 {
		if domainsJSON, errMarshal := json.Marshal(includedDomains); errMarshal == nil {
			googleSearchTool, _ = ojson.SetRawBytes(googleSearchTool, "googleSearch.includedDomains", domainsJSON)
		}
	}

	tools := ojson.GetBytesNoCopy(payload, "request.tools")
	if !tools.IsArray() {
		_ = doc.SetRawBytes("request.tools", translatorcommon.JoinRawArray([][]byte{googleSearchTool}))
		return
	}

	replaced := false
	filtered := make([][]byte, 0, len(tools.Array()))
	for _, tool := range tools.Array() {
		if tool.Get("googleSearch").Exists() {
			if !replaced {
				filtered = append(filtered, googleSearchTool)
				replaced = true
			}
			continue
		}
		filtered = append(filtered, []byte(tool.Raw))
	}
	if !replaced {
		filtered = append([][]byte{googleSearchTool}, filtered...)
	}
	_ = doc.SetRawBytes("request.tools", translatorcommon.JoinRawArray(filtered))
}

func ensureAntigravityResponsesWebSearchSystemInstructionDoc(doc *ojson.Doc, payload []byte) {
	searchPart := []byte(`{"text":""}`)
	searchPart, _ = ojson.SetBytes(searchPart, "text", antigravityWebSearchSystemInstruction)

	sys := ojson.GetBytesNoCopy(payload, "request.systemInstruction")
	if !sys.Exists() {
		instr := []byte(`{"role":"user","parts":[]}`)
		instr, _ = ojson.SetRawBytes(instr, "parts", translatorcommon.JoinRawArray([][]byte{searchPart}))
		_ = doc.SetRawBytes("request.systemInstruction", instr)
		return
	}

	var parts [][]byte
	alreadyPresent := false
	if sys.Get("parts").IsArray() {
		for _, part := range sys.Get("parts").Array() {
			if part.Get("text").String() == antigravityWebSearchSystemInstruction {
				alreadyPresent = true
			}
			parts = append(parts, []byte(part.Raw))
		}
	}
	if !alreadyPresent {
		parts = append(parts, searchPart)
	}
	_ = doc.SetRawBytes("request.systemInstruction.parts", translatorcommon.JoinRawArray(parts))
}

// ConvertOpenAIResponsesRequestToAntigravity translates an OpenAI Responses request
// to the Antigravity schema using locally registered Antigravity capabilities.
func ConvertOpenAIResponsesRequestToAntigravity(modelName string, inputRawJSON []byte, stream bool) ([]byte, error) {
	req := ConvertOpenAIResponsesRequestEnvelopeToAntigravity(context.Background(), sdktranslator.RequestEnvelope{
		Model:  modelName,
		Body:   inputRawJSON,
		Stream: stream,
	})
	return req.Body, req.Err
}

// ConvertOpenAIResponsesRequestEnvelopeToAntigravity translates an OpenAI Responses
// request and consumes request-scoped model capabilities from the envelope.
func ConvertOpenAIResponsesRequestEnvelopeToAntigravity(_ context.Context, req sdktranslator.RequestEnvelope) sdktranslator.RequestEnvelope {
	if shouldBuildAntigravityResponsesWebSearchRequest(req.Model, req.Body, req.ModelInfo) {
		req.Body, req.Err = buildAntigravityResponsesWebSearchRequest(req.Model, req.Body, req.Stream)
		return req
	}
	inputRawJSON := req.Body
	req.Body, req.Err = ConvertOpenAIResponsesRequestToGemini(req.Model, req.Body, req.Stream)
	if req.Err != nil {
		return req
	}
	req.Body = stripAntigravityResponsesGoogleSearch(req.Body)
	req.Body = rewriteOpenAIResponsesReasoningForAntigravityClaude(req.Model, req.Body)
	req.Body, req.Err = ConvertGeminiRequestToAntigravity(req.Model, req.Body, req.Stream)
	if req.Err != nil {
		return req
	}
	req.Body = stripAntigravityResponsesGoogleSearch(req.Body)
	req.Body = enableAntigravityResponsesThinkingSummary(inputRawJSON, req.Body)
	return req
}

// stripAntigravityResponsesGoogleSearch removes any native googleSearch tool block
// from the request payload when falling back to a normal chat request, because
// Antigravity only supports native search in dedicated web_search request envelopes
// and rejects requests with mixed googleSearch and function declarations.
func stripAntigravityResponsesGoogleSearch(payload []byte) []byte {
	var doc *ojson.Doc
	for _, path := range []string{"tools", "request.tools"} {
		tools := ojson.GetBytesNoCopy(payload, path)
		if !tools.IsArray() {
			continue
		}
		var filtered [][]byte
		hasGoogleSearch := false
		for _, tool := range tools.Array() {
			if tool.Get("googleSearch").Exists() {
				hasGoogleSearch = true
				continue
			}
			filtered = append(filtered, []byte(tool.Raw))
		}
		if hasGoogleSearch {
			if doc == nil {
				doc = ojson.NewDoc(payload)
			}
			if len(filtered) == 0 {
				_ = doc.Delete(path)
			} else {
				_ = doc.SetRawBytes(path, translatorcommon.JoinRawArray(filtered))
			}
		}
	}
	if doc != nil {
		payload = doc.Bytes()
	}
	return stripAntigravityServerSideToolInvocations(payload)
}

// stripAntigravityServerSideToolInvocations removes includeServerSideToolInvocations
// injected by the shared Gemini Responses translator because Antigravity does not
// support the includeServerSideToolInvocations parameter.
func stripAntigravityServerSideToolInvocations(payload []byte) []byte {
	var doc *ojson.Doc
	for _, toolConfigPath := range []string{"toolConfig", "request.toolConfig"} {
		flagPath := toolConfigPath + ".includeServerSideToolInvocations"
		if !ojson.GetBytesNoCopy(payload, flagPath).Exists() {
			continue
		}
		if doc == nil {
			doc = ojson.NewDoc(payload)
		}
		_ = doc.Delete(flagPath)
		if tc := doc.Get(toolConfigPath); tc.IsObject() && len(tc.Map()) == 0 {
			_ = doc.Delete(toolConfigPath)
		}
	}
	if doc != nil {
		return doc.Bytes()
	}
	return payload
}

// OpenAI Responses separates reasoning effort from reasoning summary visibility.
// Antigravity needs includeThoughts to emit thought parts, so effort alone would
// otherwise spend thinking tokens without returning a visible summary.
func enableAntigravityResponsesThinkingSummary(inputRawJSON, translated []byte) []byte {
	effort := ojson.GetBytesNoCopy(inputRawJSON, "reasoning.effort")
	if effort.Type != ojson.String {
		return translated
	}
	effortVal := strings.ToLower(strings.TrimSpace(effort.String()))
	if effortVal == "" || effortVal == "none" {
		return translated
	}
	summaryConfig := thinking.ExtractSummaryConfig(inputRawJSON, "openai-response")
	if summaryConfig.Mode == thinking.SummaryUnspecified {
		// When effort is set but summary visibility is omitted, enable summaries
		// by default so Antigravity emits visible thought parts (#5508).
		summaryConfig = thinking.SummaryConfig{
			Mode:   thinking.SummaryEnabled,
			Detail: "auto",
		}
	}
	return thinking.ApplySummaryConfig(translated, "antigravity", summaryConfig)
}

type antigravityClaudeReasoningSignature struct {
	Signature        string
	HasRawSignature  bool
	RawSignatureLen  int
	DetectedProvider sigcompat.SignatureProvider
}

func rewriteOpenAIResponsesReasoningForAntigravityClaude(modelName string, geminiJSON []byte) []byte {
	if sigcompat.SignatureProviderFromModelName(modelName) != sigcompat.SignatureProviderClaude {
		return geminiJSON
	}

	contents := ojson.GetBytesNoCopy(geminiJSON, "contents")
	if !contents.IsArray() {
		return geminiJSON
	}

	contentsArray := contents.Array()
	var rewrittenContents [][]byte
	ensureRewrittenContents := func(upTo int) {
		if rewrittenContents != nil {
			return
		}
		rewrittenContents = make([][]byte, 0, len(contentsArray))
		for i := 0; i < upTo; i++ {
			rewrittenContents = append(rewrittenContents, []byte(contentsArray[i].Raw))
		}
	}

	for contentIndex, content := range contentsArray {
		parts := content.Get("parts")
		if !parts.IsArray() {
			if rewrittenContents != nil {
				rewrittenContents = append(rewrittenContents, []byte(content.Raw))
			}
			continue
		}

		partsArray := parts.Array()
		var rewrittenParts [][]byte
		ensureRewrittenParts := func(upTo int) {
			if rewrittenParts != nil {
				return
			}
			rewrittenParts = make([][]byte, 0, len(partsArray))
			for i := 0; i < upTo; i++ {
				rewrittenParts = append(rewrittenParts, []byte(partsArray[i].Raw))
			}
		}

		for partIndex, part := range partsArray {
			if !part.IsObject() || part.Get("thought").Type != ojson.True {
				if rewrittenParts != nil {
					rewrittenParts = append(rewrittenParts, []byte(part.Raw))
				}
				continue
			}

			sigResult := part.Get("thoughtSignature")
			rawSignature := ""
			if sigResult.Type == ojson.String {
				rawSignature = sigResult.String()
			}
			reasoningSig := antigravityClaudeReasoningSignature{
				HasRawSignature:  sigResult.Exists(),
				RawSignatureLen:  len(rawSignature),
				DetectedProvider: sigcompat.SignatureProviderUnknown,
			}
			if rawSignature != "" {
				reasoningSig.DetectedProvider = sigcompat.DetectSignatureProviderForBlock(rawSignature, sigcompat.SignatureBlockKindClaudeThinking)
				if normalized, ok := sigcompat.CompatibleAntigravityClaudeThinkingSignature(rawSignature); ok {
					reasoningSig.Signature = normalized
				}
			}

			if reasoningSig.Signature == "" {
				ensureRewrittenParts(partIndex)
				logDroppedOpenAIResponsesAntigravityClaudeReasoning(modelName, contentIndex, partIndex, reasoningSig)
				continue
			}
			textResult := part.Get("text")
			if textResult.Type != ojson.String || strings.TrimSpace(textResult.String()) == "" {
				ensureRewrittenParts(partIndex)
				logDroppedOpenAIResponsesAntigravityClaudeEmptyReasoning(modelName, contentIndex, partIndex, reasoningSig)
				continue
			}

			if rawSignature != reasoningSig.Signature {
				ensureRewrittenParts(partIndex)
				logNormalizedOpenAIResponsesAntigravityClaudeReasoning(modelName, contentIndex, partIndex, reasoningSig)
				partDoc := ojson.NewDocString(part.Raw)
				_ = partDoc.Set("thoughtSignature", reasoningSig.Signature)
				rewrittenParts = append(rewrittenParts, partDoc.Bytes())
				continue
			}
			if rewrittenParts != nil {
				rewrittenParts = append(rewrittenParts, []byte(part.Raw))
			}
		}

		if rewrittenParts == nil {
			if rewrittenContents != nil {
				rewrittenContents = append(rewrittenContents, []byte(content.Raw))
			}
			continue
		}

		ensureRewrittenContents(contentIndex)
		if len(rewrittenParts) == 0 {
			continue
		}
		contentDoc := ojson.NewDocString(content.Raw)
		_ = contentDoc.SetRawBytes("parts", translatorcommon.JoinRawArray(rewrittenParts))
		rewrittenContents = append(rewrittenContents, contentDoc.Bytes())
	}

	if rewrittenContents == nil {
		return geminiJSON
	}

	doc := ojson.NewDoc(geminiJSON)
	if errSet := doc.SetRawBytes("contents", translatorcommon.JoinRawArray(translatorcommon.MergeAdjacentGeminiUserContents(rewrittenContents))); errSet != nil {
		log.WithError(errSet).Debug("antigravity responses translator: failed to update contents for Claude signature rewrite")
		return geminiJSON
	}
	return doc.Bytes()
}

func logDroppedOpenAIResponsesAntigravityClaudeReasoning(modelName string, contentIndex, partIndex int, sig antigravityClaudeReasoningSignature) {
	log.WithFields(log.Fields{
		"component":         "signature_sanitizer",
		"translator":        "antigravity_openai_responses",
		"target_provider":   string(sigcompat.SignatureProviderClaude),
		"action":            "drop_thinking_block",
		"reason":            "missing_or_incompatible_signature",
		"model":             modelName,
		"content_index":     contentIndex,
		"part_index":        partIndex,
		"has_signature":     sig.HasRawSignature,
		"signature_length":  sig.RawSignatureLen,
		"detected_provider": string(sig.DetectedProvider),
	}).Debug("antigravity responses translator: dropped Claude reasoning block with incompatible encrypted_content")
}

func logDroppedOpenAIResponsesAntigravityClaudeEmptyReasoning(modelName string, contentIndex, partIndex int, sig antigravityClaudeReasoningSignature) {
	log.WithFields(log.Fields{
		"component":         "signature_sanitizer",
		"translator":        "antigravity_openai_responses",
		"target_provider":   string(sigcompat.SignatureProviderClaude),
		"action":            "drop_thinking_block",
		"reason":            "empty_thinking_text",
		"model":             modelName,
		"content_index":     contentIndex,
		"part_index":        partIndex,
		"has_signature":     sig.HasRawSignature,
		"signature_length":  sig.RawSignatureLen,
		"detected_provider": string(sig.DetectedProvider),
	}).Debug("antigravity responses translator: dropped Claude reasoning block with empty thinking text")
}

func logNormalizedOpenAIResponsesAntigravityClaudeReasoning(modelName string, contentIndex, partIndex int, sig antigravityClaudeReasoningSignature) {
	log.WithFields(log.Fields{
		"component":         "signature_sanitizer",
		"translator":        "antigravity_openai_responses",
		"target_provider":   string(sigcompat.SignatureProviderClaude),
		"action":            "normalize_signature",
		"reason":            "compatible_claude_signature",
		"model":             modelName,
		"content_index":     contentIndex,
		"part_index":        partIndex,
		"has_signature":     sig.HasRawSignature,
		"signature_length":  sig.RawSignatureLen,
		"detected_provider": string(sig.DetectedProvider),
	}).Debug("antigravity responses translator: normalized Claude reasoning encrypted_content before upstream")
}

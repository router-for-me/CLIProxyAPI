package models

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

// ApplyPatchCapabilityForModelFunc requires support from every actual routing
// candidate for the exact public model ID. false also represents unknown support.
type ApplyPatchCapabilityForModelFunc func(string) bool

func codexClientEntrySupportsConversationTools(entry map[string]any, id string) bool {
	// Built-in image, video, and speech IDs can inherit a generic text template in Home.
	// This classification is a model restriction, not routing capability evidence.
	baseID := strings.ToLower(strings.TrimSpace(id))
	if index := strings.LastIndex(baseID, "/"); index != -1 {
		baseID = strings.TrimSpace(baseID[index+1:])
	}
	if isCodexClientImageOrVideoModel(baseID) {
		return false
	}

	// Hidden text models remain usable, but non-text catalog entries must not
	// advertise a conversation tool even when their executor supports it.
	supportsText := false
	hasModalities := false
	switch modalities := entry["input_modalities"].(type) {
	case []any:
		hasModalities = len(modalities) > 0
		for _, modality := range modalities {
			if modality == "text" {
				supportsText = true
			}
		}
	case []string:
		hasModalities = len(modalities) > 0
		for _, modality := range modalities {
			if modality == "text" {
				supportsText = true
			}
		}
	}
	return supportsText || (!hasModalities && entry["visibility"] != "hide")
}

func applyCodexClientApplyPatchCapability(entry map[string]any, id string, capability ApplyPatchCapabilityForModelFunc) {
	templateSupported := entry["apply_patch_tool_type"] == "freeform"
	entry["apply_patch_tool_type"] = nil
	if !codexClientEntrySupportsConversationTools(entry, id) {
		return
	}
	if capability == nil {
		if templateSupported {
			entry["apply_patch_tool_type"] = "freeform"
		}
		return
	}
	if capability(strings.TrimSpace(id)) {
		entry["apply_patch_tool_type"] = "freeform"
	}
}

// IsNonTextModelID reports whether a model ID matches a built-in non-text
// (image, video, or speech) model identifier.
func IsNonTextModelID(id string) bool {
	baseID := strings.ToLower(strings.TrimSpace(id))
	if index := strings.LastIndex(baseID, "/"); index != -1 {
		baseID = strings.TrimSpace(baseID[index+1:])
	}
	return isCodexClientImageOrVideoModel(baseID)
}

func isNonTextModelType(modelType string) bool {
	switch strings.ToLower(strings.TrimSpace(modelType)) {
	case registry.OpenAIImageModelType, "image", "video", "audio", "speech", "tts", "embedding":
		return true
	default:
		return false
	}
}

func modalitiesContainText(modalities []string) bool {
	for _, modality := range modalities {
		if strings.EqualFold(strings.TrimSpace(modality), "text") {
			return true
		}
	}
	return false
}

func isExactPureCodexRoute(id string, providersForModel ProvidersForModelFunc) bool {
	if providersForModel == nil {
		return false
	}
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return false
	}
	return allCodexClientProvidersAre(providersForModel(trimmed), "codex")
}

func codexClientEntrySupportsNativeGrammarTools(entry map[string]any, id string, model map[string]any) bool {
	if IsNonTextModelID(id) {
		return false
	}
	if isNonTextModelType(stringModelValue(model, "type")) {
		return false
	}
	if inputModalities, okInput := modelInputModalities(model); okInput && !modalitiesContainText(inputModalities) {
		return false
	}
	if outputModalities := stringSliceValue(model["supportedOutputModalities"]); len(outputModalities) > 0 && !modalitiesContainText(outputModalities) {
		return false
	}
	if info := registry.LookupModelInfo(strings.TrimSpace(id), "codex"); info != nil {
		if isNonTextModelType(info.Type) {
			return false
		}
		if len(info.SupportedOutputModalities) > 0 && !modalitiesContainText(info.SupportedOutputModalities) {
			return false
		}
	}
	// Require explicit text input modality so an empty modality intersection
	// (e.g. ["text"] intersected with ["image"]) fails closed instead of being
	// treated as unconstrained.
	switch modalities := entry["input_modalities"].(type) {
	case []any:
		for _, modality := range modalities {
			if modality == "text" {
				return true
			}
		}
	case []string:
		return modalitiesContainText(modalities)
	}
	return false
}

// applyCodexClientOpenAIGrammarToolCapability exposes an explicit boolean for
// Pi clients distinguishing native Codex Responses custom grammar tools from
// bridged apply_patch_tool_type advertisement when enable-apply-patch is true.
func applyCodexClientOpenAIGrammarToolCapability(entry map[string]any, id string, model map[string]any, templateFreeform bool, providersForModel ProvidersForModelFunc, clientVersion string) {
	delete(entry, "supports_openai_grammar_tools")
	if clientVersion != "pi" {
		return
	}
	entry["supports_openai_grammar_tools"] = templateFreeform &&
		codexClientEntrySupportsNativeGrammarTools(entry, id, model) &&
		isExactPureCodexRoute(id, providersForModel)
}

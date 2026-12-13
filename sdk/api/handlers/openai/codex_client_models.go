package openai

import (
	codexmodels "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/models"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	responsesclaude "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/claude/openai/responses"
)

func (h *OpenAIAPIHandler) codexClientModelsResponse(clientVersion ...string) map[string]any {
	version := ""
	if len(clientVersion) > 0 {
		version = clientVersion[0]
	}
	optimizeMultiAgentV2 := false
	var applyPatchCapabilityForModel codexmodels.ApplyPatchCapabilityForModelFunc
	if h != nil {
		if cfg := h.CurrentConfig(); cfg != nil {
			optimizeMultiAgentV2 = cfg.Client.Codex.OptimizeMultiAgentV2
			if cfg.Client.Codex.EnableApplyPatch {
				applyPatchCapabilityForModel = h.SupportsApplyPatchModel
			}
		}
	}
	var toolSearchCapabilityForModel codexmodels.ToolSearchCapabilityForModelFunc
	if h != nil && responsesclaude.ClientToolSearchEnabled() {
		toolSearchCapabilityForModel = h.SupportsNativeToolSearchModel
	}
	modelRegistry := registry.GetGlobalRegistry()
	response := codexmodels.BuildResponseForClientWithToolCapabilities(h.Models(), modelRegistry.GetModelProviders, modelRegistry.GetResponsesWebSearchCapability, applyPatchCapabilityForModel, toolSearchCapabilityForModel, optimizeMultiAgentV2, version)
	models, _ := response["models"].([]map[string]any)
	hideDuplicateHydrogenInCodex(models, modelRegistry)
	return response
}

// Keep the original ID in the catalog for saved sessions and explicit model selection.
func hideDuplicateHydrogenInCodex(models []map[string]any, modelRegistry *registry.ModelRegistry) {
	const baseID = "gemini-4-hydrogen"
	const legacyID = "gemini-4-hydrogen-xhigh"
	var base, legacy map[string]any
	for _, model := range models {
		switch model["slug"] {
		case baseID:
			base = model
		case legacyID:
			legacy = model
		}
	}
	if base == nil || legacy == nil || base["visibility"] != "list" {
		return
	}
	providers := modelRegistry.GetModelProviders(legacyID)
	if len(providers) != 1 || providers[0] != "antigravity" {
		return
	}
	if info := modelRegistry.GetModelInfo(baseID, "antigravity"); info != nil && info.OAuthAliasSource == legacyID {
		legacy["visibility"] = "hide"
		base["description"] = "Gemini 4 Hydrogen with selectable reasoning effort"
	}
}

// CodexClientModelsResponse builds a Codex client model response.
func CodexClientModelsResponse(models []map[string]any) map[string]any {
	return codexmodels.BuildResponse(models, nil, false)
}

// CodexClientModelsResponseWithMultiAgentV2 builds a Codex client model response
// and advertises multi-agent v2 for synthesized models when enabled.
func CodexClientModelsResponseWithMultiAgentV2(models []map[string]any, enabled bool) map[string]any {
	return codexmodels.BuildResponse(models, nil, enabled)
}

// CodexClientModelsResponseForClient builds a Codex client model response
// tailored for a specific client version.
func CodexClientModelsResponseForClient(models []map[string]any, clientVersion string, enabled bool) map[string]any {
	return codexmodels.BuildResponseForClient(models, nil, enabled, clientVersion)
}

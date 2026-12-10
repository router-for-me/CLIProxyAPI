// Package registry provides model definitions and lookup helpers for various AI providers.
// Static model metadata is loaded from the embedded models.json file and can be refreshed from network.
package registry

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
)

const (
	codexBuiltinImage15ModelID         = "gpt-image-1.5"
	codexBuiltinImageModelID           = "gpt-image-2"
	codexBuiltinImage25FlareModelID    = "gpt-image-2.5-flare"
	codexBuiltinImage25SunburstModelID = "gpt-image-2.5-sunburst"
	codexBuiltinImage25ModelID         = "gpt-image-2.5"
	codexBuiltinImage26FlareModelID    = "gpt-image-2.6-flare"
	codexBuiltinImage26SunburstModelID = "gpt-image-2.6-sunburst"
	codexBuiltinImage26ModelID         = "gpt-image-2.6"
	xaiBuiltinImageModelID             = "grok-imagine-image"
	xaiBuiltinImageQualityModelID      = "grok-imagine-image-quality"
	xaiBuiltinImage20ModelID           = "grok-imagine-image-2.0"
	xaiBuiltinVideoModelID             = "grok-imagine-video"
	xaiBuiltinVideo15ModelID           = "grok-imagine-video-1.5"
	xaiBuiltinVideo15PreviewID         = "grok-imagine-video-1.5-preview"
	xaiBuiltinVideo15LiteModelID       = "grok-imagine-video-1.5-lite"
	xaiBuiltinSpeechModelID            = "grok-tts"
	xaiBuiltinSpeechVoiceModelID       = "grok-voice-tts-1.0"
	geminiEmbedding001ModelID          = "gemini-embedding-001"
	geminiEmbedding2ModelID            = "gemini-embedding-2"
	geminiDecision1ModelID             = "gemini-decision-1"
)

// geminiEmbeddingBuiltinCreated is a display-only catalog timestamp shared by the
// built-in Gemini embedding entries.
const geminiEmbeddingBuiltinCreated int64 = 1750118400 // 2025-06-17

// geminiDecisionBuiltinCreated is a display-only catalog timestamp for the
// built-in Gemini decision entry.
const geminiDecisionBuiltinCreated int64 = 1767225600 // 2026-01-01

// staticModelsJSON mirrors the top-level structure of models.json.
type staticModelsJSON struct {
	Copilot     []*ModelInfo `json:"copilot"`
	Claude      []*ModelInfo `json:"claude"`
	Gemini      []*ModelInfo `json:"gemini"`
	Vertex      []*ModelInfo `json:"vertex"`
	AIStudio    []*ModelInfo `json:"aistudio"`
	CodexFree   []*ModelInfo `json:"codex-free"`
	CodexTeam   []*ModelInfo `json:"codex-team"`
	CodexPlus   []*ModelInfo `json:"codex-plus"`
	CodexPro    []*ModelInfo `json:"codex-pro"`
	Kimi        []*ModelInfo `json:"kimi"`
	Antigravity []*ModelInfo `json:"antigravity"`
	XAI         []*ModelInfo `json:"xai"`
	Devin       []*ModelInfo `json:"devin"`
	Meta        []*ModelInfo `json:"meta"`
	GoogleUltra []*ModelInfo `json:"google-ultra"`
}

// GetClaudeModels returns the standard Claude model definitions.
func GetClaudeModels() []*ModelInfo {
	return cloneModelInfos(getModels().Claude)
}

// GetCopilotModels returns the Copilot presets from the active model catalog.
func GetCopilotModels() []*ModelInfo {
	return cloneModelInfos(getModels().Copilot)
}

// GetGeminiModels returns the standard Gemini model definitions.
func GetGeminiModels() []*ModelInfo {
	return WithGeminiDecisionBuiltins(WithGeminiEmbeddingBuiltins(cloneModelInfos(getModels().Gemini)))
}

// GetGeminiVertexModels returns Gemini model definitions for Vertex AI.
func GetGeminiVertexModels() []*ModelInfo {
	return cloneModelInfos(getModels().Vertex)
}

// GetAIStudioModels returns model definitions for AI Studio.
func GetAIStudioModels() []*ModelInfo {
	return WithGeminiDecisionBuiltins(WithGeminiEmbeddingBuiltins(cloneModelInfos(getModels().AIStudio)))
}

// GetCodexFreeModels returns model definitions for the Codex free plan tier.
func GetCodexFreeModels() []*ModelInfo {
	return WithCodexBuiltins(cloneModelInfos(getModels().CodexFree))
}

// GetCodexTeamModels returns model definitions for the Codex team plan tier.
func GetCodexTeamModels() []*ModelInfo {
	return WithCodexBuiltins(cloneModelInfos(getModels().CodexTeam))
}

// GetCodexPlusModels returns model definitions for the Codex plus plan tier.
func GetCodexPlusModels() []*ModelInfo {
	return WithCodexBuiltins(cloneModelInfos(getModels().CodexPlus))
}

// GetCodexProModels returns model definitions for the Codex pro plan tier.
func GetCodexProModels() []*ModelInfo {
	return WithCodexBuiltins(cloneModelInfos(getModels().CodexPro))
}

// GetKimiModels returns the standard Kimi (Moonshot AI) model definitions.
func GetKimiModels() []*ModelInfo {
	return cloneModelInfos(getModels().Kimi)
}

// GetAntigravityModels returns the standard Antigravity model definitions.
func GetAntigravityModels() []*ModelInfo {
	return cloneModelInfos(getModels().Antigravity)
}

// AntigravityWebSearchModelFor returns the Antigravity model that should run a
// native web search request for modelID.
func AntigravityWebSearchModelFor(modelID string) string {
	modelID = normalizeAntigravityCapabilityModelID(modelID)
	if modelID == "" {
		return ""
	}
	for _, model := range GetGlobalRegistry().GetAvailableModelsByProvider("antigravity") {
		if model == nil {
			continue
		}
		currentModelID := normalizeAntigravityCapabilityModelID(model.ID)
		if currentModelID == "" {
			continue
		}
		if currentModelID == modelID {
			if model.SupportsWebSearch {
				return currentModelID
			}
			return ""
		}
	}
	return ""
}

// AntigravityStaticThinkingVariantSupportsWebSearch reports whether a grouped
// Antigravity thinking variant inherits native web search support from a
// static Antigravity model definition in the same thinking group.
// An explicit static native_capabilities.web_search=false on modelID vetoes
// inheritance.
func AntigravityStaticThinkingVariantSupportsWebSearch(group, modelID string, memberLevels ...string) bool {
	return antigravityStaticThinkingVariantSupportsWebSearch(getModels().Antigravity, group, modelID, memberLevels...)
}

func antigravityStaticThinkingVariantSupportsWebSearch(models []*ModelInfo, group, modelID string, memberLevels ...string) bool {
	group = normalizeAntigravityCapabilityModelID(group)
	modelID = normalizeAntigravityCapabilityModelID(modelID)
	if group == "" {
		return false
	}
	var allowedLevels map[string]struct{}
	if len(memberLevels) > 0 {
		allowedLevels = make(map[string]struct{}, len(memberLevels))
		for _, level := range memberLevels {
			if norm := strings.ToLower(strings.TrimSpace(level)); norm != "" {
				allowedLevels[norm] = struct{}{}
			}
		}
	}
	groupPrefix := group + "-"
	groupSupported := false
	for _, model := range models {
		if model == nil {
			continue
		}
		id := normalizeAntigravityCapabilityModelID(model.ID)
		if id == "" {
			continue
		}
		if modelID != "" && id == modelID {
			if model.NativeCapabilities != nil && model.NativeCapabilities.WebSearch != nil {
				return *model.NativeCapabilities.WebSearch
			}
			if model.SupportsWebSearch {
				return true
			}
		}
		if id != group {
			if !strings.HasPrefix(id, groupPrefix) {
				continue
			}
			suffix := id[len(groupPrefix):]
			if !isCanonicalAntigravityThinkingSuffix(suffix) {
				if _, listed := allowedLevels[suffix]; !listed {
					continue
				}
			}
		}
		if antigravityStaticModelAdvertisesWebSearch(model) {
			groupSupported = true
		}
	}
	return groupSupported
}

// AntigravityStaticCatalogVariantSupportsWebSearch reports whether a catalog
// Antigravity thinking variant ID (for example "gemini-4-neon-high") inherits
// native web search support from a static Antigravity model definition in the
// same thinking group.
func AntigravityStaticCatalogVariantSupportsWebSearch(modelID string) bool {
	return antigravityStaticCatalogVariantSupportsWebSearch(getModels().Antigravity, modelID)
}

func antigravityStaticCatalogVariantSupportsWebSearch(models []*ModelInfo, modelID string) bool {
	norm := normalizeAntigravityCapabilityModelID(modelID)
	if norm == "" {
		return false
	}
	sep := strings.LastIndexByte(norm, '-')
	if sep <= 0 || sep >= len(norm)-1 {
		return false
	}
	if !isCanonicalAntigravityThinkingSuffix(norm[sep+1:]) {
		return false
	}
	return antigravityStaticThinkingVariantSupportsWebSearch(models, norm[:sep], norm)
}

// AntigravityStaticModelOrVariantSupportsWebSearch reports whether modelID
// advertises native web search directly in the static Antigravity definitions
// or inherits it as a canonical thinking variant of a web-search-enabled group.
func AntigravityStaticModelOrVariantSupportsWebSearch(modelID string) bool {
	return antigravityStaticModelOrVariantSupportsWebSearch(getModels().Antigravity, modelID)
}

func antigravityStaticModelOrVariantSupportsWebSearch(models []*ModelInfo, modelID string) bool {
	norm := normalizeAntigravityCapabilityModelID(modelID)
	if norm == "" {
		return false
	}
	for _, model := range models {
		if model == nil {
			continue
		}
		if normalizeAntigravityCapabilityModelID(model.ID) == norm {
			return antigravityStaticModelAdvertisesWebSearch(model)
		}
	}
	return antigravityStaticCatalogVariantSupportsWebSearch(models, norm)
}

func isCanonicalAntigravityThinkingSuffix(suffix string) bool {
	return antigravitycatalog.ValidThinkingSuffix(suffix) &&
		antigravitycatalog.NormalizeThinkingLevelString(suffix) == suffix
}

func antigravityStaticModelAdvertisesWebSearch(model *ModelInfo) bool {
	if model == nil {
		return false
	}
	if model.NativeCapabilities != nil && model.NativeCapabilities.WebSearch != nil {
		return *model.NativeCapabilities.WebSearch
	}
	return model.SupportsWebSearch
}

// GetXAIModels returns the standard xAI Grok model definitions.
func GetXAIModels() []*ModelInfo {
	return WithXAIBuiltins(cloneModelInfos(getModels().XAI))
}

// WithCodexBuiltins injects hard-coded Codex-only model definitions that should
// not depend on remote models.json updates. Built-ins replace any matching IDs
// already present in the provided slice.
func WithCodexBuiltins(models []*ModelInfo) []*ModelInfo {
	return upsertModelInfos(models,
		codexBuiltinImage15ModelInfo(),
		codexBuiltinImageModelInfo(),
		codexBuiltinImage25FlareModelInfo(),
		codexBuiltinImage25SunburstModelInfo(),
		codexBuiltinImage25ModelInfo(),
		codexBuiltinImage26FlareModelInfo(),
		codexBuiltinImage26SunburstModelInfo(),
		codexBuiltinImage26ModelInfo(),
	)
}

// WithXAIBuiltins injects hard-coded xAI image, video, and speech model definitions
// that should not depend on remote models.json updates.
func WithXAIBuiltins(models []*ModelInfo) []*ModelInfo {
	return upsertModelInfos(models, xaiBuiltinImageModelInfo(), xaiBuiltinImageQualityModelInfo(), xaiBuiltinImage20ModelInfo(), xaiBuiltinVideoModelInfo(), xaiBuiltinVideo15ModelInfo(), xaiBuiltinVideo15PreviewModelInfo(), xaiBuiltinVideo15LiteModelInfo(), xaiBuiltinSpeechModelInfo(), xaiBuiltinSpeechVoiceModelInfo())
}

// WithGeminiEmbeddingBuiltins injects hard-coded Gemini embedding model definitions
// that should not depend on remote models.json updates.
//
// Vertex is intentionally excluded: its embedding endpoints are model-specific
// (predict instances/predictions for some models, embedContent for others), so the
// Vertex catalog must not advertise these IDs until execution is implemented.
func WithGeminiEmbeddingBuiltins(models []*ModelInfo) []*ModelInfo {
	return upsertModelInfos(models,
		geminiEmbedding001ModelInfo(),
		geminiEmbedding2ModelInfo(),
	)
}

// WithGeminiDecisionBuiltins injects the hard-coded Gemini decision model definition
// that should not depend on remote models.json updates.
//
// Vertex is intentionally excluded: the Decisions API is only available on the
// Gemini Developer API, so the Vertex catalog must not advertise this ID.
func WithGeminiDecisionBuiltins(models []*ModelInfo) []*ModelInfo {
	return upsertModelInfos(models, geminiDecision1ModelInfo())
}

func normalizeAntigravityCapabilityModelID(modelID string) string {
	modelID = strings.ToLower(strings.TrimSpace(modelID))
	if open := strings.LastIndex(modelID, "("); open >= 0 && strings.HasSuffix(modelID, ")") {
		modelID = strings.TrimSpace(modelID[:open])
	}
	return modelID
}

func codexBuiltinImage15ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage15ModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 1.5",
		Version:     codexBuiltinImage15ModelID,
	}
}

func codexBuiltinImageModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImageModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2",
		Version:     codexBuiltinImageModelID,
	}
}

func codexBuiltinImage25FlareModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage25FlareModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.5 Flare",
		Version:     codexBuiltinImage25FlareModelID,
	}
}

func codexBuiltinImage25SunburstModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage25SunburstModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.5 Sunburst",
		Version:     codexBuiltinImage25SunburstModelID,
	}
}

func codexBuiltinImage25ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage25ModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.5",
		Version:     codexBuiltinImage25ModelID,
	}
}

func codexBuiltinImage26FlareModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage26FlareModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.6 Flare",
		Version:     codexBuiltinImage26FlareModelID,
	}
}

func codexBuiltinImage26SunburstModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage26SunburstModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.6 Sunburst",
		Version:     codexBuiltinImage26SunburstModelID,
	}
}

func codexBuiltinImage26ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          codexBuiltinImage26ModelID,
		Object:      "model",
		Created:     1704067200, // 2024-01-01
		OwnedBy:     "openai",
		Type:        "openai",
		DisplayName: "GPT Image 2.6",
		Version:     codexBuiltinImage26ModelID,
	}
}

func xaiBuiltinImageModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinImageModelID,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Image",
		Name:        xaiBuiltinImageModelID,
		Description: "xAI Grok image generation model.",
	}
}

func xaiBuiltinImageQualityModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinImageQualityModelID,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Image Quality",
		Name:        xaiBuiltinImageQualityModelID,
		Description: "xAI Grok higher-fidelity image generation model.",
	}
}

func xaiBuiltinImage20ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinImage20ModelID,
		Object:      "model",
		Created:     1786060800, // 2026-08-07
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Image 2.0",
		Name:        xaiBuiltinImage20ModelID,
		Description: "xAI Grok image generation model.",
	}
}

func xaiBuiltinVideoModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinVideoModelID,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Video",
		Name:        xaiBuiltinVideoModelID,
		Description: "xAI Grok video generation model.",
	}
}

func xaiBuiltinVideo15ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinVideo15ModelID,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Video 1.5",
		Name:        xaiBuiltinVideo15ModelID,
		Description: "xAI Grok video generation model.",
	}
}

func xaiBuiltinVideo15PreviewModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinVideo15PreviewID,
		Object:      "model",
		Created:     1735689600, // 2025-01-01
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Imagine Video 1.5 Preview",
		Name:        xaiBuiltinVideo15PreviewID,
		Description: "Compatibility alias for the xAI Grok video generation model.",
	}
}

func xaiBuiltinVideo15LiteModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:                        xaiBuiltinVideo15LiteModelID,
		Object:                    "model",
		Created:                   1787702400, // 2026-08-26
		OwnedBy:                   "xai",
		Type:                      "xai",
		DisplayName:               "Grok Imagine Video 1.5 Lite",
		Name:                      xaiBuiltinVideo15LiteModelID,
		Description:               "xAI Grok Imagine Video 1.5 Lite supports text-to-video and image-to-video generation. Output pricing per second: $0.02 at 480p, $0.03 at 720p, and $0.14 at 1080p.",
		SupportedInputModalities:  []string{"text", "image"},
		SupportedOutputModalities: []string{"video"},
	}
}

func xaiBuiltinSpeechModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinSpeechModelID,
		Object:      "model",
		Created:     1773619200, // 2026-03-16
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok TTS",
		Name:        xaiBuiltinSpeechModelID,
		Description: "xAI Grok unary text-to-speech model.",
	}
}

func xaiBuiltinSpeechVoiceModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:          xaiBuiltinSpeechVoiceModelID,
		Object:      "model",
		Created:     1773619200, // 2026-03-16
		OwnedBy:     "xai",
		Type:        "xai",
		DisplayName: "Grok Voice TTS 1.0",
		Name:        xaiBuiltinSpeechVoiceModelID,
		Description: "xAI Grok unary text-to-speech model.",
	}
}

func geminiEmbedding001ModelInfo() *ModelInfo {
	return geminiEmbeddingModelInfo(
		geminiEmbedding001ModelID,
		"Gemini Embedding 001",
		"Stable Gemini text embedding model. Batch requests use batchEmbedContents.",
	)
}

func geminiEmbedding2ModelInfo() *ModelInfo {
	return geminiEmbeddingModelInfo(
		geminiEmbedding2ModelID,
		"Gemini Embedding 2",
		"Gemini multimodal embedding model. Batch requests use batchEmbedContents.",
	)
}

func geminiEmbeddingModelInfo(id, displayName, description string) *ModelInfo {
	return &ModelInfo{
		ID:                         id,
		Object:                     "model",
		Created:                    geminiEmbeddingBuiltinCreated,
		OwnedBy:                    "google",
		Type:                       "gemini",
		DisplayName:                displayName,
		Name:                       "models/" + id,
		Description:                description,
		SupportedGenerationMethods: []string{"embedContent", "batchEmbedContents"},
	}
}

func geminiDecision1ModelInfo() *ModelInfo {
	return &ModelInfo{
		ID:                         geminiDecision1ModelID,
		Object:                     "model",
		Created:                    geminiDecisionBuiltinCreated,
		OwnedBy:                    "google",
		Type:                       "gemini",
		DisplayName:                "Gemini Decision 1",
		Name:                       "models/" + geminiDecision1ModelID,
		Description:                "Gemini structured-decision model. Non-streaming, returns calibrated probabilities, and emits zero output tokens.",
		SupportedGenerationMethods: []string{"decisions"},
	}
}

func upsertModelInfos(models []*ModelInfo, extras ...*ModelInfo) []*ModelInfo {
	if len(extras) == 0 {
		return models
	}

	extraIDs := make(map[string]struct{}, len(extras))
	extraList := make([]*ModelInfo, 0, len(extras))
	for _, extra := range extras {
		if extra == nil {
			continue
		}
		id := strings.TrimSpace(extra.ID)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		if _, exists := extraIDs[key]; exists {
			continue
		}
		extraIDs[key] = struct{}{}
		extraList = append(extraList, cloneModelInfo(extra))
	}

	if len(extraList) == 0 {
		return models
	}

	filtered := make([]*ModelInfo, 0, len(models)+len(extraList))
	for _, model := range models {
		if model == nil {
			continue
		}
		id := strings.TrimSpace(model.ID)
		if id == "" {
			continue
		}
		if _, exists := extraIDs[strings.ToLower(id)]; exists {
			continue
		}
		filtered = append(filtered, model)
	}

	filtered = append(filtered, extraList...)
	return filtered
}

// cloneModelInfos returns a shallow copy of the slice with each element deep-cloned.
func cloneModelInfos(models []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return nil
	}
	out := make([]*ModelInfo, len(models))
	for i, m := range models {
		out[i] = cloneModelInfo(m)
	}
	return out
}

// GetStaticModelDefinitionsByChannel returns static model definitions for a given channel/provider.
// It returns nil when the channel is unknown.
//
// Supported channels:
//   - claude
//   - gemini
//   - gemini-interactions
//   - vertex
//   - aistudio
//   - codex
//   - kimi
//   - antigravity
//   - xai
//   - devin
//   - copilot
//   - meta
func GetStaticModelDefinitionsByChannel(channel string) []*ModelInfo {
	return cloneModelInfos(staticModelDefinitionsByChannel(strings.ToLower(strings.TrimSpace(channel))))
}

// staticModelDefinitionsByChannel returns read-only catalog entries for a normalized channel.
func staticModelDefinitionsByChannel(channel string) []*ModelInfo {
	data := getModels()
	if data == nil {
		data = &staticModelsJSON{}
	}
	switch channel {
	case "claude":
		return data.Claude
	case "gemini", "gemini-interactions":
		return WithGeminiDecisionBuiltins(WithGeminiEmbeddingBuiltins(data.Gemini))
	case "vertex":
		return data.Vertex
	case "aistudio":
		return WithGeminiDecisionBuiltins(WithGeminiEmbeddingBuiltins(data.AIStudio))
	case "codex":
		return WithCodexBuiltins(data.CodexPro)
	case "kimi", "kimi-ai", "kimi.ai", "kimi.com":
		return data.Kimi
	case "antigravity":
		return data.Antigravity
	case "xai", "x-ai", "grok":
		return WithXAIBuiltins(data.XAI)
	case "copilot":
		return data.Copilot
	case "devin":
		return devinModelDefinitions()
	case "meta", "muse":
		return data.Meta
	case "google-ultra":
		return GetGoogleUltraModels()
	default:
		return nil
	}
}

// NativeModelGenerationMethods returns the generation methods of a model catalog entry
// that serve native, non-chat actions such as embeddings and the Decisions API. Chat-only
// methods are dropped on purpose so callers can keep their existing advertised surface.
func NativeModelGenerationMethods(methods []string) []string {
	var out []string
	for _, method := range methods {
		switch strings.TrimSpace(method) {
		case "embedContent", "batchEmbedContents", "decisions":
			out = append(out, strings.TrimSpace(method))
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// LookupStaticModelInfoByChannel searches one provider-specific static section.
// A channel-qualified query can also match a bare catalog ID.
// It does not fall back across providers, so callers can preserve provenance.
func LookupStaticModelInfoByChannel(modelID, channel string) *ModelInfo {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return nil
	}
	channel = strings.ToLower(strings.TrimSpace(channel))
	models := staticModelDefinitionsByChannel(channel)
	if model := findStaticModel(models, modelID); model != nil {
		return cloneModelInfo(model)
	}
	if prefix, nativeID, qualified := strings.Cut(modelID, "/"); qualified && nativeID != "" && strings.EqualFold(prefix, channel) {
		model := findStaticModel(models, nativeID)
		if lowerID := strings.ToLower(nativeID); model == nil && lowerID != nativeID {
			model = findStaticModel(models, lowerID)
		}
		if model != nil {
			info := cloneModelInfo(model)
			info.ID = channel + "/" + info.ID
			return info
		}
	}
	if channel == "claude" {
		for _, familyID := range claudeFamilyModelIDs(modelID) {
			if model := findStaticModel(models, familyID); model != nil {
				return cloneModelInfo(model)
			}
		}
	}
	return nil
}

// GetMetaModels returns the standard Meta Muse model definitions.
func GetMetaModels() []*ModelInfo {
	return cloneModelInfos(getModels().Meta)
}

// GetGoogleUltraModels returns the Google AI Ultra plan release model definitions.
// Plan tokens cannot call models.list; if a remote models.json omits google-ultra,
// this falls back to the built-in release catalog.
func GetGoogleUltraModels() []*ModelInfo {
	if models := getModels().GoogleUltra; len(models) > 0 {
		return cloneModelInfos(models)
	}
	return defaultGoogleUltraModels()
}

func defaultGoogleUltraModels() []*ModelInfo {
	return []*ModelInfo{
		{
			ID:                  "gemini-4-hydrogen",
			Object:              "model",
			OwnedBy:             "google",
			Type:                "google-ultra",
			DisplayName:         "Gemini 4 Hydrogen",
			Name:                "models/gemini-4-hydrogen",
			Version:             "4.0",
			Description:         "Gemini 4 Hydrogen (Google AI Ultra plan)",
			ContextLength:       1048576,
			InputTokenLimit:     1048576,
			OutputTokenLimit:    65536,
			MaxCompletionTokens: 65536,
			Thinking: &ThinkingSupport{
				Min:            128,
				Max:            65535,
				DynamicAllowed: true,
				Levels:         []string{"low", "medium", "high", "xhigh"},
			},
			SupportedInputModalities:  []string{"text", "image", "audio", "video"},
			SupportedOutputModalities: []string{"text"},
		},
		{
			ID:                  "gemini-4-neon",
			Object:              "model",
			OwnedBy:             "google",
			Type:                "google-ultra",
			DisplayName:         "Gemini 4 Neon",
			Name:                "models/gemini-4-neon",
			Version:             "4.0",
			Description:         "Gemini 4 Neon (Google AI Ultra plan)",
			ContextLength:       1048576,
			InputTokenLimit:     1048576,
			OutputTokenLimit:    65536,
			MaxCompletionTokens: 65536,
			Thinking: &ThinkingSupport{
				Min:            128,
				Max:            65535,
				DynamicAllowed: true,
				Levels:         []string{"low", "medium", "high", "xhigh"},
			},
			SupportedInputModalities:  []string{"text", "image", "audio", "video"},
			SupportedOutputModalities: []string{"text"},
		},
		{
			ID:                  "gemini-4-carbon",
			Object:              "model",
			OwnedBy:             "google",
			Type:                "google-ultra",
			DisplayName:         "Gemini 4 Carbon",
			Name:                "models/gemini-4-carbon",
			Version:             "4.0",
			Description:         "Gemini 4 Carbon (Google AI Ultra plan)",
			ContextLength:       1048576,
			InputTokenLimit:     1048576,
			OutputTokenLimit:    65536,
			MaxCompletionTokens: 65536,
			Thinking: &ThinkingSupport{
				Min:            128,
				Max:            65535,
				DynamicAllowed: true,
				Levels:         []string{"low", "medium", "high"},
			},
			SupportedInputModalities:  []string{"text", "image", "audio", "video"},
			SupportedOutputModalities: []string{"text"},
		},
		{
			ID:                  "gemini-3.5-flash-lite",
			Object:              "model",
			OwnedBy:             "google",
			Type:                "google-ultra",
			DisplayName:         "Gemini 3.5 Flash Lite",
			Name:                "models/gemini-3.5-flash-lite",
			Version:             "3.5",
			Description:         "Gemini 3.5 Flash Lite (Google AI Ultra plan)",
			ContextLength:       1048576,
			InputTokenLimit:     1048576,
			OutputTokenLimit:    65536,
			MaxCompletionTokens: 65536,
			Thinking: &ThinkingSupport{
				Min:            128,
				Max:            32768,
				DynamicAllowed: true,
				Levels:         []string{"minimal", "low", "medium", "high"},
			},
			SupportedInputModalities:  []string{"text", "image", "audio", "video"},
			SupportedOutputModalities: []string{"text"},
		},
		{
			ID:                  "gemini-flash-lite-latest",
			Object:              "model",
			OwnedBy:             "google",
			Type:                "google-ultra",
			DisplayName:         "Gemini Flash-Lite Latest",
			Name:                "models/gemini-flash-lite-latest",
			Version:             "3.5",
			Description:         "Gemini Flash-Lite Latest (Google AI Ultra plan)",
			ContextLength:       1048576,
			InputTokenLimit:     1048576,
			OutputTokenLimit:    65536,
			MaxCompletionTokens: 65536,
			Thinking: &ThinkingSupport{
				Min:            128,
				Max:            32768,
				DynamicAllowed: true,
				Levels:         []string{"minimal", "low", "medium", "high"},
			},
			SupportedInputModalities:  []string{"text", "image", "audio", "video"},
			SupportedOutputModalities: []string{"text"},
		},
	}
}

// LookupStaticModelInfo searches all static model definitions for a model by ID.
// Returns nil if no matching model is found.
func LookupStaticModelInfo(modelID string) *ModelInfo {
	return lookupStaticModelInfo(modelID, devinModelDefinitions())
}

func lookupStaticModelInfo(modelID string, additionalCatalog []*ModelInfo) *ModelInfo {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return nil
	}
	if channel, _, qualified := strings.Cut(modelID, "/"); qualified {
		if info := LookupStaticModelInfoByChannel(modelID, channel); info != nil {
			return info
		}
	}

	data := getModels()
	if data == nil {
		data = &staticModelsJSON{}
	}
	for _, models := range [][]*ModelInfo{
		data.Claude,
		data.Gemini,
		data.Vertex,
		data.AIStudio,
		data.CodexPro,
		data.Kimi,
		data.Antigravity,
		data.XAI,
		data.Meta,
		data.Copilot,
		data.GoogleUltra,
		// Keep the existing lookup order for bare IDs shared with independent catalogs.
		additionalCatalog,
	} {
		if model := findStaticModel(models, modelID); model != nil {
			return cloneModelInfo(model)
		}
	}
	if strings.HasPrefix(modelID, "claude-") {
		return LookupStaticModelInfoByChannel(modelID, "claude")
	}
	return nil
}

func findStaticModel(models []*ModelInfo, modelID string) *ModelInfo {
	for _, model := range models {
		if model != nil && model.ID == modelID {
			return model
		}
	}
	return nil
}

// claudeFamilyModelIDs returns the catalog IDs a Claude model variant may belong
// to: without a "[...]" context suffix, then also without a "-YYYYMMDD" date.
func claudeFamilyModelIDs(modelID string) []string {
	if !strings.HasPrefix(modelID, "claude-") {
		return nil
	}
	var ids []string
	base := modelID
	if i := strings.IndexByte(base, '['); i > 0 && strings.HasSuffix(base, "]") {
		base = base[:i]
		ids = append(ids, base)
	}
	if n := len(base); n > 9 && base[n-9] == '-' && isEightDigits(base[n-8:]) {
		ids = append(ids, base[:n-9])
	}
	return ids
}

func isEightDigits(s string) bool {
	if len(s) != 8 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

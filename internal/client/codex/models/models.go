// Package models builds model catalogs for official Codex clients.
package models

import (
	"bytes"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

const codexClientCatalogMaxBytes = 1 << 20

type codexClientModelsPayload struct {
	Models []map[string]any `json:"models"`
}

// ProvidersForModelFunc returns the providers registered for a model.
type ProvidersForModelFunc func(string) []string

// WebSearchCapabilityForModelFunc returns explicit conservative capability
// metadata for an exact public model ID. nil means unknown.
type WebSearchCapabilityForModelFunc func(string) *bool

// ToolSearchCapabilityForModelFunc reports whether every credential serving a
// public model ID can receive Codex tool_search as Anthropic native tool search.
type ToolSearchCapabilityForModelFunc func(id string) bool

var (
	codexClientModelTemplatesMu       sync.Mutex
	codexClientModelTemplatesLoaded   bool
	codexClientModelTemplatesRevision uint64
	codexClientModelTemplates         map[string]map[string]any
	codexClientDefaultTemplate        map[string]any
	codexClientModelTemplatesErr      error
)

var codexClientAllowedReasoningLevels = map[string]struct{}{
	"none":       {},
	"minimal":    {},
	"low":        {},
	"medium":     {},
	"high":       {},
	"xhigh":      {},
	"max":        {},
	"ultra":      {},
	"persistent": {},
}

var codexClientLegacyAllowedReasoningLevels = map[string]struct{}{
	"none":    {},
	"minimal": {},
	"low":     {},
	"medium":  {},
	"high":    {},
	"xhigh":   {},
}

// BuildResponse builds a Codex client model response from available models.
func BuildResponse(availableModels []map[string]any, providersForModel ProvidersForModelFunc, optimizeMultiAgentV2 bool) map[string]any {
	return BuildResponseForClient(availableModels, providersForModel, optimizeMultiAgentV2, "")
}

// BuildResponseForClient builds a Codex client model response from available models
// tailored for a specific client version.
func BuildResponseForClient(availableModels []map[string]any, providersForModel ProvidersForModelFunc, optimizeMultiAgentV2 bool, clientVersion string) map[string]any {
	return BuildResponseForClientWithCPACapabilities(availableModels, providersForModel, registry.GetGlobalRegistry().GetResponsesWebSearchCapability, optimizeMultiAgentV2, clientVersion)
}

// BuildResponseForClientWithCPACapabilities builds a client response while
// allowing Home to supply capability metadata independent of the local registry.
func BuildResponseForClientWithCPACapabilities(availableModels []map[string]any, providersForModel ProvidersForModelFunc, webSearchCapabilityForModel WebSearchCapabilityForModelFunc, optimizeMultiAgentV2 bool, clientVersion string) map[string]any {
	return BuildResponseForClientWithToolCapabilities(availableModels, providersForModel, webSearchCapabilityForModel, nil, nil, optimizeMultiAgentV2, clientVersion)
}

// BuildResponseForClientWithToolCapabilities adds executor-backed tool support
// independently of template metadata and legacy provider restrictions.
func BuildResponseForClientWithToolCapabilities(availableModels []map[string]any, providersForModel ProvidersForModelFunc, webSearchCapabilityForModel WebSearchCapabilityForModelFunc, applyPatchCapabilityForModel ApplyPatchCapabilityForModelFunc, toolSearchCapabilityForModel ToolSearchCapabilityForModelFunc, optimizeMultiAgentV2 bool, clientVersion string) map[string]any {
	return BuildResponseForClientWithSearchToolRoutes(availableModels, providersForModel, nil, webSearchCapabilityForModel, applyPatchCapabilityForModel, toolSearchCapabilityForModel, optimizeMultiAgentV2, clientVersion)
}

// BuildResponseForClientWithSearchToolRoutes lets Home supply routing evidence
// for supports_search_tool without the other provider-dependent metadata.
// A nil searchToolProvidersForModel uses providersForModel. A nil
// toolSearchCapabilityForModel keeps Claude routes from advertising search.
func BuildResponseForClientWithSearchToolRoutes(availableModels []map[string]any, providersForModel, searchToolProvidersForModel ProvidersForModelFunc, webSearchCapabilityForModel WebSearchCapabilityForModelFunc, applyPatchCapabilityForModel ApplyPatchCapabilityForModelFunc, toolSearchCapabilityForModel ToolSearchCapabilityForModelFunc, optimizeMultiAgentV2 bool, clientVersion string) map[string]any {
	grammarProviders := searchToolProvidersForModel
	if grammarProviders == nil {
		grammarProviders = providersForModel
	}
	return BuildResponseForClientWithRouteCapabilities(availableModels, providersForModel, searchToolProvidersForModel, grammarProviders, webSearchCapabilityForModel, applyPatchCapabilityForModel, toolSearchCapabilityForModel, optimizeMultiAgentV2, clientVersion)
}

// BuildResponseForClientWithRouteCapabilities lets Home supply independent
// routing evidence for search tools and Pi native OpenAI grammar tools without
// altering other provider-dependent catalog fields.
func BuildResponseForClientWithRouteCapabilities(availableModels []map[string]any, providersForModel, searchToolProvidersForModel, grammarToolProvidersForModel ProvidersForModelFunc, webSearchCapabilityForModel WebSearchCapabilityForModelFunc, applyPatchCapabilityForModel ApplyPatchCapabilityForModelFunc, toolSearchCapabilityForModel ToolSearchCapabilityForModelFunc, optimizeMultiAgentV2 bool, clientVersion string) map[string]any {
	return map[string]any{
		"models": buildCodexClientModelsWithToolCapabilities(availableModels, providersForModel, searchToolProvidersForModel, grammarToolProvidersForModel, webSearchCapabilityForModel, applyPatchCapabilityForModel, toolSearchCapabilityForModel, optimizeMultiAgentV2, clientVersion),
	}
}

// MarshalCompact serializes a Codex client catalog as a single JSON line.
// HTML escaping is disabled so instruction text is not expanded into \u003c sequences.
func MarshalCompact(payload any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if errEncode := encoder.Encode(payload); errEncode != nil {
		return nil, errEncode
	}
	body := bytes.TrimRight(buf.Bytes(), "\n")
	if len(body) < codexClientCatalogMaxBytes {
		return body, nil
	}
	return deduplicateCodexCatalogBaseInstructions(body)
}

func deduplicateCodexCatalogBaseInstructions(body []byte) ([]byte, error) {
	doc := ojson.NewDoc(body)
	models := doc.Get("models")
	if !models.IsArray() {
		return body, nil
	}
	changed := false
	for idx, entry := range models.Array() {
		base := entry.Get("base_instructions")
		tmpl := entry.Get("model_messages.instructions_template")
		if base.Type != ojson.String || tmpl.Type != ojson.String || base.String() == "" || base.String() != tmpl.String() {
			continue
		}
		if errSet := doc.Set("models."+strconv.Itoa(idx)+".base_instructions", ""); errSet != nil {
			return nil, errSet
		}
		changed = true
	}
	if !changed {
		return body, nil
	}
	return doc.Bytes(), nil
}

func buildCodexClientModels(models []map[string]any, providersForModel ProvidersForModelFunc, webSearchCapabilityForModel WebSearchCapabilityForModelFunc, optimizeMultiAgentV2 bool, clientVersion string) []map[string]any {
	return buildCodexClientModelsWithToolCapabilities(models, providersForModel, nil, nil, webSearchCapabilityForModel, nil, nil, optimizeMultiAgentV2, clientVersion)
}

func buildCodexClientModelsWithToolCapabilities(models []map[string]any, providersForModel, searchToolProvidersForModel, grammarToolProvidersForModel ProvidersForModelFunc, webSearchCapabilityForModel WebSearchCapabilityForModelFunc, applyPatchCapabilityForModel ApplyPatchCapabilityForModelFunc, toolSearchCapabilityForModel ToolSearchCapabilityForModelFunc, optimizeMultiAgentV2 bool, clientVersion string) []map[string]any {
	templates, defaultTemplate, errLoadCodexClientModelTemplates := loadCodexClientModelTemplates()
	if errLoadCodexClientModelTemplates != nil || defaultTemplate == nil {
		return nil
	}
	if searchToolProvidersForModel == nil {
		searchToolProvidersForModel = providersForModel
	}
	if grammarToolProvidersForModel == nil {
		grammarToolProvidersForModel = providersForModel
	}

	result := make([]map[string]any, 0, len(models))
	for _, model := range models {
		id := strings.TrimSpace(stringModelValue(model, "id"))
		if id == "" {
			continue
		}

		metadataID := codexClientMetadataModelID(id)

		if template, ok := templates[metadataID]; ok {
			entry := cloneCodexClientModelMap(template)
			entry["slug"] = id
			if inherited := stringSliceValue(entry["input_modalities"]); len(inherited) > 0 {
				filtered := filterCodexTemplateInputModalities(inherited)
				entry["input_modalities"] = filtered
				if !hasImageModality(filtered) {
					delete(entry, "supports_image_detail_original")
				}
			}
			info := registry.LookupModelInfo(id)
			applyCodexClientModelCapabilities(entry, id, metadataID, info, model, providersForModel, clientVersion)
			applyCodexClientDisplayName(entry, model)
			applyCodexClientDescription(entry, model)
			applyCodexClientBaseInstructions(entry, model)
			applyCodexClientMaxContextLengthOverride(entry, model)
			applyCodexClientMaxTokens(entry, model)
			if thinkingSupport := codexClientThinkingSupport(model); thinkingSupport != nil {
				applyCodexClientThinkingMetadata(entry, thinkingSupport, clientVersion)
			}
			applyCodexClientProviderCapabilities(entry, id, providersForModel)
			applyCodexClientSearchToolSupport(entry, id, true, searchToolProvidersForModel, toolSearchCapabilityForModel)
			applyCPAWebSearchCapability(entry, id, webSearchCapabilityForModel, clientVersion)
			sanitizeCodexClientReasoningMetadata(entry, clientVersion)
			applyCodexClientVisibilityOverride(entry, id)
			if optimizeMultiAgentV2 {
				entry["multi_agent_version"] = "v2"
			}
			applyCodexClientDevinDisplayName(entry, id, model, providersForModel)
			templateFreeform := entry["apply_patch_tool_type"] == "freeform"
			applyCodexClientApplyPatchCapability(entry, id, applyPatchCapabilityForModel)
			applyCodexClientOpenAIGrammarToolCapability(entry, id, model, templateFreeform, grammarToolProvidersForModel, clientVersion)
			result = append(result, entry)
			continue
		}

		entry := cloneCodexClientModelMap(defaultTemplate)
		applyCodexClientModelMetadataWithProviders(entry, id, model, providersForModel, optimizeMultiAgentV2, clientVersion)
		applyCodexClientMaxTokens(entry, model)
		applyCodexClientSearchToolSupport(entry, id, false, searchToolProvidersForModel, toolSearchCapabilityForModel)
		applyCPAWebSearchCapability(entry, id, webSearchCapabilityForModel, clientVersion)
		sanitizeCodexClientReasoningMetadata(entry, clientVersion)
		applyCodexClientVisibilityOverride(entry, id)
		applyCodexClientDevinDisplayName(entry, id, model, providersForModel)
		applyCodexClientApplyPatchCapability(entry, id, applyPatchCapabilityForModel)
		applyCodexClientOpenAIGrammarToolCapability(entry, id, model, false, grammarToolProvidersForModel, clientVersion)
		result = append(result, entry)
	}

	applyCodexClientNonTemplatePriorities(result, templates)

	sort.SliceStable(result, func(i, j int) bool {
		return codexClientModelPriority(result[i]) < codexClientModelPriority(result[j])
	})

	return result
}

func maxCodexClientTemplatePriority(templates map[string]map[string]any) int {
	maxPriority := 0
	for _, template := range templates {
		priority := codexClientModelPriority(template)
		if priority > maxPriority {
			maxPriority = priority
		}
	}
	return maxPriority
}

func applyCodexClientNonTemplatePriorities(result []map[string]any, templates map[string]map[string]any) {
	if len(result) == 0 {
		return
	}

	basePriority := maxCodexClientTemplatePriority(templates)
	type nonTemplateEntry struct {
		index       int
		displayName string
		slug        string
	}

	pending := make([]nonTemplateEntry, 0)
	for index, entry := range result {
		slug := stringModelValue(entry, "slug")
		if _, ok := templates[codexClientMetadataModelID(slug)]; ok {
			continue
		}
		displayName := stringModelValue(entry, "display_name")
		if displayName == "" {
			displayName = slug
		}
		pending = append(pending, nonTemplateEntry{
			index:       index,
			displayName: displayName,
			slug:        slug,
		})
	}

	sort.SliceStable(pending, func(i, j int) bool {
		left := strings.ToLower(pending[i].displayName)
		right := strings.ToLower(pending[j].displayName)
		if left == right {
			return pending[i].slug < pending[j].slug
		}
		return left < right
	})

	for rank, entry := range pending {
		result[entry.index]["priority"] = basePriority + 100*(rank+1)
	}
}

func loadCodexClientModelTemplates() (map[string]map[string]any, map[string]any, error) {
	raw, revision := registry.GetCodexClientModelsSnapshot()
	return loadCodexClientModelTemplatesSnapshot(raw, revision)
}

func loadCodexClientModelTemplatesSnapshot(raw []byte, revision uint64) (map[string]map[string]any, map[string]any, error) {
	codexClientModelTemplatesMu.Lock()
	defer codexClientModelTemplatesMu.Unlock()
	if codexClientModelTemplatesLoaded && codexClientModelTemplatesRevision == revision {
		return codexClientModelTemplates, codexClientDefaultTemplate, codexClientModelTemplatesErr
	}

	var payload codexClientModelsPayload
	err := json.Unmarshal(raw, &payload)
	var templates map[string]map[string]any
	var defaultTemplate map[string]any
	if err == nil {
		templates = make(map[string]map[string]any, len(payload.Models))
		for _, model := range payload.Models {
			slug := strings.TrimSpace(stringModelValue(model, "slug"))
			if slug == "" {
				continue
			}
			// Route-dependent Pi capability flags must not be supplied by templates.
			delete(model, "supports_decisions")
			delete(model, "supports_openai_grammar_tools")
			templates[slug] = cloneCodexClientModelMap(model)
			if defaultTemplate == nil || slug == "gpt-5.5" {
				defaultTemplate = cloneCodexClientModelMap(model)
			}
		}
	}

	codexClientModelTemplatesLoaded = true
	codexClientModelTemplatesRevision = revision
	codexClientModelTemplates = templates
	codexClientDefaultTemplate = defaultTemplate
	codexClientModelTemplatesErr = err
	return codexClientModelTemplates, codexClientDefaultTemplate, codexClientModelTemplatesErr
}

func codexClientMetadataModelID(id string) string {
	id = strings.TrimSpace(id)
	if info := registry.LookupModelInfo(id); info != nil {
		if metadataID := strings.TrimSpace(info.MetadataModelID); metadataID != "" {
			return metadataID
		}
	}
	if idx := strings.Index(id, "/"); idx != -1 {
		base := strings.TrimSpace(id[idx+1:])
		if info := registry.LookupModelInfo(base); info != nil && strings.TrimSpace(info.MetadataModelID) != "" {
			return strings.TrimSpace(info.MetadataModelID)
		}
		return base
	}
	return id
}

func applyCodexClientDisplayName(entry map[string]any, model map[string]any) {
	if displayName := stringModelValue(model, "display_name"); displayName != "" {
		entry["display_name"] = displayName
	}
}

func applyCodexClientDevinDisplayName(entry map[string]any, id string, model map[string]any, providersForModel ProvidersForModelFunc) {
	if !isCodexClientDevinModel(id, model, entry, providersForModel) {
		return
	}
	displayName := stringModelValue(entry, "display_name")
	if displayName == "" {
		displayName = id
	}
	trimmed := strings.TrimSpace(displayName)
	if strings.HasSuffix(trimmed, " (Devin)") {
		return
	}
	if strings.HasSuffix(strings.ToLower(trimmed), " (devin)") {
		entry["display_name"] = trimmed[:len(trimmed)-len(" (devin)")] + " (Devin)"
		return
	}
	if strings.HasSuffix(strings.ToLower(trimmed), "(devin)") {
		entry["display_name"] = strings.TrimSpace(trimmed[:len(trimmed)-len("(devin)")]) + " (Devin)"
		return
	}
	entry["display_name"] = trimmed + " (Devin)"
}

func isCodexClientDevinModel(id string, model map[string]any, entry map[string]any, providersForModel ProvidersForModelFunc) bool {
	idLower := strings.ToLower(strings.TrimSpace(id))
	if strings.HasPrefix(idLower, "devin/") {
		return true
	}
	if idx := strings.Index(idLower, "/"); idx != -1 {
		rest := idLower[idx+1:]
		if strings.HasPrefix(rest, "devin/") {
			return true
		}
	}
	if entry != nil {
		slugLower := strings.ToLower(strings.TrimSpace(stringModelValue(entry, "slug")))
		if strings.HasPrefix(slugLower, "devin/") {
			return true
		}
		if idx := strings.Index(slugLower, "/"); idx != -1 {
			rest := slugLower[idx+1:]
			if strings.HasPrefix(rest, "devin/") {
				return true
			}
		}
		if strings.EqualFold(strings.TrimSpace(stringModelValue(entry, "type")), "devin") {
			return true
		}
		if strings.EqualFold(strings.TrimSpace(stringModelValue(entry, "owned_by")), "cognition") {
			return true
		}
	}
	if model != nil {
		if strings.EqualFold(strings.TrimSpace(stringModelValue(model, "type")), "devin") {
			return true
		}
		if strings.EqualFold(strings.TrimSpace(stringModelValue(model, "owned_by")), "cognition") {
			return true
		}
	}
	if info := registry.LookupModelInfo(id); info != nil {
		if strings.EqualFold(info.Type, "devin") || strings.EqualFold(info.OwnedBy, "cognition") || strings.HasPrefix(strings.ToLower(info.ID), "devin/") {
			return true
		}
	} else if idx := strings.Index(id, "/"); idx != -1 {
		base := strings.TrimSpace(id[idx+1:])
		if info := registry.LookupModelInfo(base); info != nil {
			if strings.EqualFold(info.Type, "devin") || strings.EqualFold(info.OwnedBy, "cognition") || strings.HasPrefix(strings.ToLower(info.ID), "devin/") {
				return true
			}
		}
	}
	if providersForModel != nil {
		providers := providersForModel(id)
		if len(providers) == 0 && strings.Contains(id, "/") {
			idx := strings.Index(id, "/")
			base := strings.TrimSpace(id[idx+1:])
			providers = providersForModel(base)
		}
		for _, p := range providers {
			if strings.EqualFold(strings.TrimSpace(p), "devin") {
				return true
			}
		}
	}
	return false
}

func applyCodexClientDescription(entry map[string]any, model map[string]any) {
	if description := stringModelValue(model, "description"); description != "" {
		entry["description"] = description
	}
}

func applyCodexClientBaseInstructions(entry map[string]any, model map[string]any) {
	if baseInstructions := stringModelValue(model, "base_instructions"); baseInstructions != "" {
		entry["base_instructions"] = baseInstructions
	}
}

func applyCodexClientModelCapabilities(entry map[string]any, id, metadataID string, info *registry.ModelInfo, model map[string]any, providersForModel ProvidersForModelFunc, clientVersion string) {
	if info != nil && info.Type == registry.OpenAIImageModelType {
		entry["visibility"] = "hide"
		delete(entry, "input_modalities")
		delete(entry, "supports_image_detail_original")
		return
	}

	var providers []string
	if providersForModel != nil {
		providers = providersForModel(id)
		if len(providers) == 0 && strings.Contains(id, "/") {
			idx := strings.Index(id, "/")
			base := strings.TrimSpace(id[idx+1:])
			providers = providersForModel(base)
		}
	}

	isAlias := metadataID != "" && !strings.EqualFold(id, metadataID)
	templateBaselineModalities := stringSliceValue(entry["input_modalities"])

	var constrainedModalities []string
	hasModalitiesConstraint := false
	hasUndeclaredProvider := false
	for _, p := range providers {
		pInfo := lookupProviderDynamicModelInfo(id, p)
		isCodex := strings.EqualFold(strings.TrimSpace(p), "codex")
		var mods []string
		hasMods := false
		if pInfo != nil {
			switch {
			case pInfo.ExplicitInputModalities:
				mods = pInfo.SupportedInputModalities
				hasMods = true
			case len(pInfo.SupportedInputModalities) > 0:
				mods = pInfo.SupportedInputModalities
				hasMods = true
			case !isCodex && isAlias:
				mods = []string{}
				hasMods = true
			}
		}
		if !hasMods && (pInfo == nil || !pInfo.ExplicitInputModalities) {
			routeLookupID := id
			if pInfo != nil {
				if routeMeta := strings.TrimSpace(pInfo.MetadataModelID); routeMeta != "" {
					routeLookupID = routeMeta
				} else if routeID := strings.TrimSpace(pInfo.ID); routeID != "" {
					routeLookupID = routeID
				}
			}
			if staticInfo := lookupProviderStaticModelInfo(routeLookupID, p); staticInfo != nil && len(staticInfo.SupportedInputModalities) > 0 {
				mods = staticInfo.SupportedInputModalities
				hasMods = true
			}
		}
		if hasMods {
			if mods == nil {
				mods = []string{}
			}
			if !hasModalitiesConstraint {
				constrainedModalities = append([]string(nil), mods...)
				hasModalitiesConstraint = true
			} else {
				constrainedModalities = intersectStringSlices(constrainedModalities, mods)
			}
		} else {
			hasUndeclaredProvider = true
		}
	}
	if hasModalitiesConstraint && hasUndeclaredProvider {
		constrainedModalities = intersectStringSlices(constrainedModalities, templateBaselineModalities)
	}
	if !hasModalitiesConstraint && len(providers) == 0 {
		if modelModalities, okModel := modelInputModalities(model); okModel {
			constrainedModalities = modelModalities
			hasModalitiesConstraint = true
		} else if info != nil && (info.ExplicitInputModalities || len(info.SupportedInputModalities) > 0) {
			mods := info.SupportedInputModalities
			if mods == nil {
				mods = []string{}
			}
			constrainedModalities = append([]string(nil), mods...)
			hasModalitiesConstraint = true
		} else if metadataID != "" {
			if staticInfo := registry.LookupStaticModelInfo(metadataID); staticInfo != nil && len(staticInfo.SupportedInputModalities) > 0 {
				constrainedModalities = append([]string(nil), staticInfo.SupportedInputModalities...)
				hasModalitiesConstraint = true
			}
		}
	}
	if hasModalitiesConstraint {
		codexModalities := filterCodexInputModalities(constrainedModalities)
		entry["input_modalities"] = codexModalities
		if hasImageModality(codexModalities) {
			if current, okBool := entry["supports_image_detail_original"].(bool); !okBool || current {
				entry["supports_image_detail_original"] = true
			}
		} else {
			delete(entry, "supports_image_detail_original")
		}
	}

	var constrainedThinking *registry.ThinkingSupport
	hasThinkingConstraint := false
	for _, p := range providers {
		pInfo := registry.LookupModelInfo(id, p)
		if pInfo == nil && strings.Contains(id, "/") {
			idx := strings.Index(id, "/")
			pInfo = registry.LookupModelInfo(strings.TrimSpace(id[idx+1:]), p)
		}
		if pInfo == nil {
			continue
		}
		isCodex := strings.EqualFold(strings.TrimSpace(p), "codex")
		if (!isCodex && isAlias) || pInfo.ExplicitThinking {
			hasThinkingConstraint = true
			pThinking := pInfo.Thinking
			if pThinking == nil {
				pThinking = &registry.ThinkingSupport{Levels: []string{}}
			}
			if constrainedThinking == nil {
				constrainedThinking = pThinking
			} else {
				constrainedThinking = intersectThinkingSupport(constrainedThinking, pThinking)
			}
		}
	}
	if !hasThinkingConstraint && info != nil && info.ExplicitThinking {
		pThinking := info.Thinking
		if pThinking == nil {
			pThinking = &registry.ThinkingSupport{Levels: []string{}}
		}
		constrainedThinking = pThinking
		hasThinkingConstraint = true
	}
	if hasThinkingConstraint && constrainedThinking != nil {
		applyCodexClientThinkingMetadata(entry, constrainedThinking, clientVersion)
		return
	}
	// Preserve native template effort descriptions, but only advertise declared modes.
	if info == nil || info.Thinking == nil {
		info = registry.LookupStaticModelInfo(metadataID)
	}
	var modes []string
	if info != nil && info.Thinking != nil {
		modes = info.Thinking.Modes
	}
	applyCodexClientModes(entry, modes)
}

func intersectThinkingSupport(a, b *registry.ThinkingSupport) *registry.ThinkingSupport {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	levels := intersectStringSlices(a.Levels, b.Levels)
	min := a.Min
	if b.Min > min {
		min = b.Min
	}
	max := a.Max
	if b.Max > 0 && (max == 0 || b.Max < max) {
		max = b.Max
	}
	return &registry.ThinkingSupport{
		Min:            min,
		Max:            max,
		ZeroAllowed:    a.ZeroAllowed && b.ZeroAllowed,
		DynamicAllowed: a.DynamicAllowed && b.DynamicAllowed,
		Levels:         levels,
		Modes:          intersectStringSlices(a.Modes, b.Modes),
	}
}

func intersectStringSlices(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return []string{}
	}
	bMap := make(map[string]struct{}, len(b))
	for _, item := range b {
		bMap[strings.ToLower(strings.TrimSpace(item))] = struct{}{}
	}
	out := make([]string, 0, len(a))
	seen := make(map[string]struct{}, len(a))
	for _, item := range a {
		key := strings.ToLower(strings.TrimSpace(item))
		if _, inB := bMap[key]; inB {
			if _, inSeen := seen[key]; !inSeen {
				seen[key] = struct{}{}
				out = append(out, item)
			}
		}
	}
	return out
}

func applyCodexClientMaxContextLengthOverride(entry map[string]any, model map[string]any) {
	if maxContextLength := intModelValue(model, "max_context_length"); maxContextLength > 0 {
		entry["context_window"] = maxContextLength
		entry["max_context_window"] = maxContextLength
	}
}

func applyCodexClientMaxTokens(entry map[string]any, model map[string]any) {
	if maxCompletionTokens := intModelValue(model, "max_completion_tokens"); maxCompletionTokens > 0 {
		entry["max_tokens"] = maxCompletionTokens
	}
}

func applyCPAWebSearchCapability(entry map[string]any, id string, capabilityForModel WebSearchCapabilityForModelFunc, clientVersion string) {
	// Templates must not supply runtime capability claims or leak CPA-only fields.
	delete(entry, "cpa_capabilities")
	if clientVersion != "cpa" || capabilityForModel == nil {
		return
	}
	if supported := capabilityForModel(strings.TrimSpace(id)); supported != nil {
		entry["cpa_capabilities"] = map[string]any{"web_search": *supported}
	}
}

func applyCodexClientProviderCapabilities(entry map[string]any, id string, providersForModel ProvidersForModelFunc) {
	if providersForModel != nil && !isPureCodexProvider(id, providersForModel) {
		entry["prefer_websockets"] = false
		entry["service_tiers"] = []any{}
		nullCodexClientRequiredOptions(entry)
	}
}

// nullCodexClientRequiredOptions clears capabilities that non-Codex models must not advertise.
// Codex requires these keys to be present; omitting them rejects the entire catalog.
func nullCodexClientRequiredOptions(entry map[string]any) {
	entry["apply_patch_tool_type"] = nil
	entry["tool_mode"] = "direct"
	entry["use_responses_lite"] = false
	entry["supports_reasoning_effort_updates"] = false
	if _, exists := entry["supports_image_detail_original"]; exists {
		entry["supports_image_detail_original"] = false
	}
	entry["upgrade"] = nil
	entry["availability_nux"] = nil
}

const (
	codexClientFallbackInstructions         = "You are Codex, a coding agent. You and the user share one workspace."
	codexClientFallbackMinimalClientVersion = "0.124.0"
)

// useCompactCodexClientInstructions replaces cloned template prompts with a short literal.
// Both the legacy and canonical instruction fields must be present for catalog decoding.
func useCompactCodexClientInstructions(entry map[string]any) {
	entry["base_instructions"] = codexClientFallbackInstructions
	entry["model_messages"] = map[string]any{
		"instructions_template":  codexClientFallbackInstructions,
		"instructions_variables": nil,
		"approvals":              nil,
		"collaboration_modes":    nil,
		"auto_review":            nil,
		"permissions":            nil,
		"multi_agent":            nil,
	}
}

func isPureCodexProvider(id string, providersForModel ProvidersForModelFunc) bool {
	if providersForModel == nil {
		return true
	}
	return allCodexClientProvidersAre(codexClientModelProviders(id, providersForModel), "codex")
}

// codexClientModelProviders resolves the providers serving a model, falling
// back to the base ID for prefixed aliases.
func codexClientModelProviders(id string, providersForModel ProvidersForModelFunc) []string {
	providers := providersForModel(id)
	if len(providers) == 0 && strings.Contains(id, "/") {
		idx := strings.Index(id, "/")
		base := strings.TrimSpace(id[idx+1:])
		providers = providersForModel(base)
	}
	return providers
}

// allCodexClientProvidersAre reports whether providers is non-empty and every
// entry is the named provider.
func allCodexClientProvidersAre(providers []string, name string) bool {
	if len(providers) == 0 {
		return false
	}
	for _, provider := range providers {
		if !strings.EqualFold(strings.TrimSpace(provider), name) {
			return false
		}
	}
	return true
}

// applyCodexClientSearchToolSupport keeps supports_search_tool only when every
// route serving the model can close Codex's client tool_search loop: pure Codex
// template models, or pure Claude models whose every credential supports
// Anthropic native tool search. Mixed and unknown routes fail closed.
func applyCodexClientSearchToolSupport(entry map[string]any, id string, templateModel bool, providersForModel ProvidersForModelFunc, toolSearchCapabilityForModel ToolSearchCapabilityForModelFunc) {
	supportsSearch, _ := entry["supports_search_tool"].(bool)
	if !supportsSearch {
		return
	}

	if providersForModel == nil {
		if !templateModel {
			entry["supports_search_tool"] = false
		}
		return
	}

	providers := codexClientModelProviders(id, providersForModel)
	if allCodexClientProvidersAre(providers, "claude") && toolSearchCapabilityForModel != nil && toolSearchCapabilityForModel(id) {
		return
	}
	if !templateModel || !allCodexClientProvidersAre(providers, "codex") {
		entry["supports_search_tool"] = false
	}
}

func applyCodexClientModelMetadata(entry map[string]any, id string, model map[string]any, optimizeMultiAgentV2 bool, clientVersion string) {
	applyCodexClientModelMetadataWithProviders(entry, id, model, nil, optimizeMultiAgentV2, clientVersion)
}

func applyCodexClientModelMetadataWithProviders(entry map[string]any, id string, model map[string]any, providersForModel ProvidersForModelFunc, optimizeMultiAgentV2 bool, clientVersion string) {
	info := registry.LookupModelInfo(id)

	displayName := stringModelValue(model, "display_name")
	description := stringModelValue(model, "description")
	contextWindow := intModelValue(model, "context_length")
	thinkingSupport := codexClientThinkingSupport(model)

	if info != nil {
		if displayName == "" {
			displayName = strings.TrimSpace(info.DisplayName)
		}
		if info.Description != "" {
			description = info.Description
		}
		if contextWindow <= 0 && info.ContextLength > 0 {
			contextWindow = info.ContextLength
		}
		if thinkingSupport == nil {
			thinkingSupport = info.Thinking
		}
	}
	if info != nil && info.Type == registry.OpenAIImageModelType {
		entry["visibility"] = "hide"
		delete(entry, "input_modalities")
		delete(entry, "supports_image_detail_original")
	} else {
		entry["visibility"] = "list"
		if inherited := stringSliceValue(entry["input_modalities"]); len(inherited) > 0 {
			applyCodexClientTemplateInputModalitiesMetadata(entry, inherited)
		}
		if modelModalities, okModel := modelInputModalities(model); okModel {
			applyCodexClientInputModalitiesMetadata(entry, modelModalities)
		} else if resolved, okResolved := resolveNonTemplateInputModalities(id, info, providersForModel, stringSliceValue(entry["input_modalities"])); okResolved {
			applyCodexClientInputModalitiesMetadata(entry, resolved)
		}
	}
	applyCodexClientThinkingMetadata(entry, thinkingSupport, clientVersion)

	if maxContextWindow := intModelValue(model, "max_context_length"); maxContextWindow > 0 {
		contextWindow = maxContextWindow
	}

	if displayName == "" {
		displayName = id
	}
	if description == "" {
		description = id
	}

	entry["slug"] = id
	entry["display_name"] = displayName
	entry["description"] = description
	entry["minimal_client_version"] = codexClientFallbackMinimalClientVersion
	entry["supported_in_api"] = true
	entry["prefer_websockets"] = false
	if optimizeMultiAgentV2 {
		entry["multi_agent_version"] = "v2"
	}
	entry["service_tiers"] = []any{}
	nullCodexClientRequiredOptions(entry)

	if contextWindow > 0 {
		entry["context_window"] = contextWindow
		entry["max_context_window"] = contextWindow
	}

	if plans, ok := model["available_in_plans"]; ok {
		entry["available_in_plans"] = cloneCodexClientModelValue(plans)
	}
	// Codex 0.156+ caps an explicit model_catalog_url body at 1MiB. Cloning the
	// full template instructions onto every non-template model exceeds that limit
	// and the client keeps its bundled catalog.
	useCompactCodexClientInstructions(entry)
}

func codexClientThinkingSupport(model map[string]any) *registry.ThinkingSupport {
	raw, ok := model["thinking"]
	if !ok || raw == nil {
		return nil
	}
	switch thinking := raw.(type) {
	case *registry.ThinkingSupport:
		return thinking
	case registry.ThinkingSupport:
		return &thinking
	}
	data, errMarshal := json.Marshal(raw)
	if errMarshal != nil {
		return nil
	}
	var thinking registry.ThinkingSupport
	if errUnmarshal := json.Unmarshal(data, &thinking); errUnmarshal != nil {
		return nil
	}
	return &thinking
}

func applyCodexClientVisibilityOverride(entry map[string]any, id string) {
	if isCodexClientImageOrVideoModel(id) {
		entry["visibility"] = "hide"
	}
}

// isCodexClientImageOrVideoModel reports catalog IDs that are not chat models.
// Speech IDs are included so the Codex client does not offer them as text models.
func isCodexClientImageOrVideoModel(id string) bool {
	target := strings.TrimSpace(id)
	if idx := strings.Index(target, "/"); idx != -1 {
		target = strings.TrimSpace(target[idx+1:])
	}
	switch target {
	case "grok-imagine-image-quality", "gpt-image-1.5", "gpt-image-2", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst", "gpt-image-2.5", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst", "gpt-image-2.6", "grok-imagine-image", "grok-imagine-image-2.0", "grok-imagine-video", "grok-imagine-video-1.5", "grok-imagine-video-1.5-preview", "grok-tts", "grok-voice-tts-1.0":
		return true
	default:
		return false
	}
}

func modelInputModalities(model map[string]any) ([]string, bool) {
	if model == nil {
		return nil, false
	}
	raw, exists := model["supportedInputModalities"]
	if !exists || raw == nil {
		return nil, false
	}
	switch typed := raw.(type) {
	case []string:
		return append([]string(nil), typed...), true
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out, true
	default:
		return nil, false
	}
}

func lookupProviderDynamicModelInfo(id, provider string) *registry.ModelInfo {
	p := strings.ToLower(strings.TrimSpace(provider))
	if p == "" {
		return nil
	}
	reg := registry.GetGlobalRegistry()
	if info := reg.GetModelInfo(id, p); info != nil {
		return info
	}
	if idx := strings.Index(id, "/"); idx != -1 {
		if info := reg.GetModelInfo(strings.TrimSpace(id[idx+1:]), p); info != nil {
			return info
		}
	}
	return nil
}

func lookupProviderStaticModelInfo(lookupID, provider string) *registry.ModelInfo {
	p := strings.ToLower(strings.TrimSpace(provider))
	lookupID = strings.TrimSpace(lookupID)
	if p == "" || lookupID == "" {
		return nil
	}
	if info := registry.LookupStaticModelInfoByChannel(lookupID, p); info != nil {
		return info
	}
	if idx := strings.Index(lookupID, "/"); idx != -1 {
		if info := registry.LookupStaticModelInfoByChannel(strings.TrimSpace(lookupID[idx+1:]), p); info != nil {
			return info
		}
	}
	return nil
}

func resolveNonTemplateInputModalities(id string, info *registry.ModelInfo, providersForModel ProvidersForModelFunc, fallbackBaseline []string) ([]string, bool) {
	if providersForModel != nil {
		providers := codexClientModelProviders(id, providersForModel)
		var constrained []string
		hasConstraint := false
		hasUndeclaredProvider := false
		for _, p := range providers {
			pInfo := lookupProviderDynamicModelInfo(id, p)
			var mods []string
			hasMods := false
			if pInfo != nil && (pInfo.ExplicitInputModalities || len(pInfo.SupportedInputModalities) > 0) {
				mods = pInfo.SupportedInputModalities
				hasMods = true
			} else if pInfo == nil || !pInfo.ExplicitInputModalities {
				lookupID := id
				if pInfo != nil {
					if routeMeta := strings.TrimSpace(pInfo.MetadataModelID); routeMeta != "" {
						lookupID = routeMeta
					} else if routeID := strings.TrimSpace(pInfo.ID); routeID != "" {
						lookupID = routeID
					}
				}
				if staticInfo := lookupProviderStaticModelInfo(lookupID, p); staticInfo != nil && len(staticInfo.SupportedInputModalities) > 0 {
					mods = staticInfo.SupportedInputModalities
					hasMods = true
				}
			}
			if hasMods {
				if mods == nil {
					mods = []string{}
				}
				if !hasConstraint {
					constrained = append([]string(nil), mods...)
					hasConstraint = true
				} else {
					constrained = intersectStringSlices(constrained, mods)
				}
			} else {
				hasUndeclaredProvider = true
			}
		}
		if hasConstraint {
			if hasUndeclaredProvider {
				constrained = intersectStringSlices(constrained, fallbackBaseline)
			}
			return constrained, true
		}
		if len(providers) > 0 {
			return nil, false
		}
	}
	if info != nil && (info.ExplicitInputModalities || len(info.SupportedInputModalities) > 0) {
		return info.SupportedInputModalities, true
	}
	if info != nil && !info.ExplicitInputModalities {
		lookupID := strings.TrimSpace(info.MetadataModelID)
		if lookupID == "" {
			lookupID = id
		}
		if staticInfo := registry.LookupStaticModelInfo(lookupID); staticInfo != nil && len(staticInfo.SupportedInputModalities) > 0 {
			return staticInfo.SupportedInputModalities, true
		}
	}
	return nil, false
}

func applyCodexClientTemplateInputModalitiesMetadata(entry map[string]any, modalities []string) {
	if len(modalities) == 0 {
		return
	}
	setCodexClientNonTemplateInputModalities(entry, filterCodexTemplateInputModalities(modalities))
}

func applyCodexClientInputModalitiesMetadata(entry map[string]any, modalities []string) {
	setCodexClientNonTemplateInputModalities(entry, filterCodexInputModalities(modalities))
}

func setCodexClientNonTemplateInputModalities(entry map[string]any, codexModalities []any) {
	entry["input_modalities"] = codexModalities
	if hasImageModality(codexModalities) {
		entry["supports_image_detail_original"] = false
	} else {
		delete(entry, "supports_image_detail_original")
	}
}

// filterCodexInputModalities retains input modalities declared in models.json or
// route configuration that Codex clients recognize.
func filterCodexInputModalities(modalities []string) []any {
	if len(modalities) == 0 {
		return []any{}
	}
	codexModalities := make([]any, 0, 3)
	seen := make(map[string]struct{}, 3)
	for _, raw := range modalities {
		switch modality := strings.ToLower(strings.TrimSpace(raw)); modality {
		case "text", "image", "audio":
			if _, ok := seen[modality]; ok {
				continue
			}
			seen[modality] = struct{}{}
			codexModalities = append(codexModalities, modality)
		}
	}
	return codexModalities
}

// filterCodexTemplateInputModalities restricts template-inherited fallback
// modalities to text and image so undeclared models never inherit audio from
// codex_client_models.json templates.
func filterCodexTemplateInputModalities(modalities []string) []any {
	if len(modalities) == 0 {
		return []any{}
	}
	codexModalities := make([]any, 0, 2)
	seen := make(map[string]struct{}, 2)
	for _, raw := range modalities {
		switch modality := strings.ToLower(strings.TrimSpace(raw)); modality {
		case "text", "image":
			if _, ok := seen[modality]; ok {
				continue
			}
			seen[modality] = struct{}{}
			codexModalities = append(codexModalities, modality)
		}
	}
	return codexModalities
}

func hasImageModality(modalities []any) bool {
	for _, m := range modalities {
		if s, ok := m.(string); ok && s == "image" {
			return true
		}
	}
	return false
}

func applyCodexClientThinkingMetadata(entry map[string]any, thinking *registry.ThinkingSupport, clientVersion string) {
	if thinking == nil {
		// The fallback template is shared with models that have no mode support.
		applyCodexClientModes(entry, nil)
		return
	}

	levels := make([]any, 0, len(thinking.Levels))
	modes := thinking.Modes
	defaultLevel := ""
	firstLevel := ""
	for _, rawLevel := range thinking.Levels {
		level := normalizeCodexClientReasoningLevel(rawLevel, clientVersion)
		if level == "ultra" {
			// Older configurations listed Ultra alongside ordinary levels.
			modes = append(slices.Clip(modes), level)
			continue
		}
		if level == "" || level == "persistent" {
			continue
		}
		if firstLevel == "" {
			firstLevel = level
		}
		if (defaultLevel == "" && level != "none") || level == "medium" {
			defaultLevel = level
		}
		levels = append(levels, map[string]any{
			"effort":      level,
			"description": codexClientReasoningDescription(level),
		})
	}
	if len(levels) == 0 {
		entry["supported_reasoning_levels"] = levels
		delete(entry, "default_reasoning_level")
		return
	}
	if defaultLevel == "" {
		defaultLevel = firstLevel
	}

	entry["supported_reasoning_levels"] = levels
	entry["default_reasoning_level"] = defaultLevel
	applyCodexClientModes(entry, modes)
}

// Modes are picker options, never defaults or substitutes for a model's native levels.
func applyCodexClientModes(entry map[string]any, modes []string) {
	raw, ok := entry["supported_reasoning_levels"].([]any)
	if !ok {
		return
	}
	declared := make(map[string]bool, len(modes))
	for _, mode := range modes {
		declared[strings.ToLower(strings.TrimSpace(mode))] = true
	}
	levels := raw[:0]
	for _, item := range raw {
		preset, _ := item.(map[string]any)
		effort := strings.ToLower(strings.TrimSpace(stringModelValue(preset, "effort")))
		if effort == "ultra" || effort == "persistent" {
			if !declared[effort] {
				continue
			}
			delete(declared, effort)
		}
		levels = append(levels, item)
	}
	for _, mode := range []string{"ultra", "persistent"} {
		if declared[mode] && len(levels) > 0 {
			levels = append(levels, map[string]any{"effort": mode, "description": codexClientReasoningDescription(mode)})
		}
	}
	entry["supported_reasoning_levels"] = levels
}

func sanitizeCodexClientReasoningMetadata(entry map[string]any, clientVersion string) {
	rawLevels, ok := entry["supported_reasoning_levels"].([]any)
	if !ok {
		return
	}

	levels := make([]any, 0, len(rawLevels))
	preferred := normalizeCodexClientReasoningLevel(stringModelValue(entry, "default_reasoning_level"), clientVersion)
	defaultLevel := ""
	for _, rawLevelEntry := range rawLevels {
		levelEntry, ok := rawLevelEntry.(map[string]any)
		if !ok {
			continue
		}
		level := normalizeCodexClientReasoningLevel(stringModelValue(levelEntry, "effort"), clientVersion)
		if level == "" {
			continue
		}
		if level == "persistent" {
			// Check the final messages after model overrides and compact fallback instructions.
			messages, _ := entry["model_messages"].(map[string]any)
			budget, _ := messages["persistent_turn_budget"].(map[string]any)
			if stringModelValue(messages, "persistent_instructions") == "" || intModelValue(budget, "budget_seconds") <= 0 {
				continue
			}
		}
		clonedEntry := cloneCodexClientModelMap(levelEntry)
		clonedEntry["effort"] = level
		levels = append(levels, clonedEntry)
		if level != "ultra" && level != "persistent" && (defaultLevel == "" || level == preferred) {
			defaultLevel = level
		}
	}

	entry["supported_reasoning_levels"] = levels
	if defaultLevel == "" {
		delete(entry, "default_reasoning_level")
	} else {
		entry["default_reasoning_level"] = defaultLevel
	}
}

func normalizeCodexClientReasoningLevel(rawLevel string, clientVersion string) string {
	level := strings.ToLower(strings.TrimSpace(rawLevel))
	if !supportsExtendedReasoningLevels(clientVersion) {
		if _, ok := codexClientLegacyAllowedReasoningLevels[level]; !ok {
			return ""
		}
		return level
	}
	if _, ok := codexClientAllowedReasoningLevels[level]; !ok {
		return ""
	}
	if level == "persistent" && !supportsPersistentReasoningLevel(clientVersion) {
		return ""
	}
	return level
}

// supportsExtendedReasoningLevels reports whether the given clientVersion supports
// extended reasoning effort levels ("max" and "ultra"), which require Codex CLI >= 0.144.0.
// If the version is empty or unparseable, it returns true to preserve modern features.
func supportsExtendedReasoningLevels(clientVersion string) bool {
	return codexClientVersionAtLeast(clientVersion, "0.144.0")
}

func supportsPersistentReasoningLevel(clientVersion string) bool {
	return codexClientVersionAtLeast(clientVersion, "0.177.1")
}

func codexClientVersionAtLeast(clientVersion string, minimum string) bool {
	clientVersion = strings.TrimSpace(clientVersion)
	if clientVersion == "" {
		return true
	}
	cmp, ok := compareDottedVersions(clientVersion, minimum)
	if !ok {
		return true
	}
	return cmp >= 0
}

func parseDottedVersion(version string) []int64 {
	version = strings.TrimSpace(version)
	if strings.HasPrefix(version, "v") || strings.HasPrefix(version, "V") {
		version = version[1:]
	}
	if idx := strings.IndexAny(version, "-+"); idx != -1 {
		version = version[:idx]
	}
	parts := strings.Split(version, ".")
	nums := make([]int64, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		num, errParse := strconv.ParseInt(part, 10, 64)
		if errParse != nil || num < 0 {
			return nil
		}
		nums = append(nums, num)
	}
	return nums
}

func compareDottedVersions(a, b string) (int, bool) {
	numsA := parseDottedVersion(a)
	numsB := parseDottedVersion(b)
	if len(numsA) == 0 || len(numsB) == 0 {
		return 0, false
	}
	maxLen := len(numsA)
	if len(numsB) > maxLen {
		maxLen = len(numsB)
	}
	for i := 0; i < maxLen; i++ {
		var valA, valB int64
		if i < len(numsA) {
			valA = numsA[i]
		}
		if i < len(numsB) {
			valB = numsB[i]
		}
		if valA < valB {
			return -1, true
		}
		if valA > valB {
			return 1, true
		}
	}
	return 0, true
}

func codexClientReasoningDescription(level string) string {
	switch level {
	case "none":
		return "No reasoning"
	case "minimal":
		return "Fastest responses with minimal reasoning"
	case "low":
		return "Fast responses with lighter reasoning"
	case "medium":
		return "Balances speed and reasoning depth for everyday tasks"
	case "high":
		return "Greater reasoning depth for complex problems"
	case "xhigh":
		return "Extra high reasoning depth for complex problems"
	case "max":
		return "Maximum available reasoning depth for complex problems"
	case "ultra":
		return "Maximum reasoning with automatic task delegation"
	case "persistent":
		return "Keep working on long-running tasks"
	default:
		return level
	}
}

func codexClientModelPriority(model map[string]any) int {
	if priority, ok := model["priority"].(int); ok {
		return priority
	}
	if priority, ok := model["priority"].(float64); ok {
		return int(priority)
	}
	return 100
}

func stringSliceValue(value any) []string {
	switch typed := value.(type) {
	case []string:
		return typed
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func stringModelValue(model map[string]any, key string) string {
	if model == nil {
		return ""
	}
	value, ok := model[key]
	if !ok {
		return ""
	}
	if s, ok := value.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func intModelValue(model map[string]any, key string) int {
	if model == nil {
		return 0
	}
	switch value := model[key].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	default:
		return 0
	}
}

func cloneCodexClientModelMap(model map[string]any) map[string]any {
	if model == nil {
		return nil
	}
	cloned := make(map[string]any, len(model))
	for key, value := range model {
		cloned[key] = cloneCodexClientModelValue(value)
	}
	return cloned
}

func cloneCodexClientModelValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return cloneCodexClientModelMap(typed)
	case []any:
		cloned := make([]any, len(typed))
		for i, entry := range typed {
			cloned[i] = cloneCodexClientModelValue(entry)
		}
		return cloned
	case []string:
		return append([]string(nil), typed...)
	default:
		return value
	}
}

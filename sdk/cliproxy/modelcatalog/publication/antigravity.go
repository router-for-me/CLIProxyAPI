package publication

import (
	"maps"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// AntigravityOptions controls publication, not probe authorization or storage.
// GroupWebSearch optionally restores already resolved group inheritance; explicit
// per-model values in the hints take precedence.
type AntigravityOptions struct {
	Business       bool
	Excluded       []string
	Aliases        []config.OAuthModelAlias
	GroupWebSearch map[string]bool
}

type antigravityCatalog struct {
	sdkauth.AntigravityModelCapabilityHints
	static                            []*ModelInfo
	business                          bool
	groupWebSearch, explicitWebSearch map[string]bool
}

// BuildAntigravityCatalog returns independently writable public routes and native
// candidates. Nil ModelIDs means unknown; an empty non-nil map authorizes none.
// The host adds plugins, settings and credential prefixes after this step.
func BuildAntigravityCatalog(static []*ModelInfo, hints sdkauth.AntigravityModelCapabilityHints, opts AntigravityOptions) (models, candidates []*ModelInfo) {
	catalog := antigravityCatalog{
		AntigravityModelCapabilityHints: hints,
		static:                          static,
		business:                        opts.Business,
		groupWebSearch:                  opts.GroupWebSearch,
		explicitWebSearch:               NormalizeAntigravityThinkingWebSearch(hints.ThinkingWebSearch),
	}
	if len(catalog.groupWebSearch) == 0 {
		catalog.groupWebSearch = AntigravityGroupWebSearch(static, hints.ThinkingGroups)
	}
	base := make([]*ModelInfo, 0, len(static))
	for _, m := range static {
		if m == nil {
			continue
		}
		id := sdkauth.NormalizeAntigravityModelID(m.ID)
		if _, ok := hints.ModelIDs[id]; hints.ModelIDs != nil && !ok {
			continue
		}
		if !catalog.allowed(id) {
			continue
		}
		base = append(base, registry.CloneModelInfo(m))
	}
	build := func(models []*ModelInfo, excluded []string, reserved map[string]struct{}) []*ModelInfo {
		models = addAntigravityCatalogModelInfos(models, catalog, excluded)
		models = synthesizeAntigravityDeprecatedModelInfos(models, catalog, excluded)
		models = applyAntigravityFetchedModelCapabilities(models, catalog)
		models = ApplyExcludedModels(models, excluded)
		return synthesizeAntigravityBareGeminiFamilyModels(models, catalog, excluded, reserved)
	}
	candidates = build(cloneAntigravityModelInfos(base), nil, nil)
	models = build(base, opts.Excluded, explicitOAuthAliasTargets(opts.Aliases))
	return ApplyOAuthAliases(opts.Aliases, models), candidates
}

func (c *antigravityCatalog) allowed(id string) bool {
	if _, blocked := c.UnavailableModelIDs[id]; blocked {
		return false
	}
	switch id {
	case sdkauth.AntigravityOrchestratorProModelID, sdkauth.AntigravityOrchestratorProG1ModelID, sdkauth.AntigravityOrchestratorWorkerModelID:
		// Persisted grants retain the exact upstream IDs, but not live descriptors.
		_, listed := c.ModelIDs[id]
		return c.business && listed
	}
	return true
}

func applyAntigravityFetchedModelCapabilities(models []*ModelInfo, hints antigravityCatalog) []*ModelInfo {
	explicitWS := hints.explicitWebSearch
	if len(models) == 0 || (len(hints.WebSearchModelIDs) == 0 && len(hints.ModelThinkingLevels) == 0 && len(explicitWS) == 0) {
		return models
	}

	for _, model := range models {
		if model == nil {
			continue
		}
		modelID := sdkauth.NormalizeAntigravityModelID(model.ID)
		if _, ok := hints.WebSearchModelIDs[modelID]; ok {
			model.SupportsWebSearch = true
		}
		explicit, hasExplicit := explicitWS[modelID]
		if !hasExplicit && model.SourceModelID != "" {
			explicit, hasExplicit = explicitWS[sdkauth.NormalizeAntigravityModelID(model.SourceModelID)]
		}
		if hasExplicit {
			ws := explicit
			model.SupportsWebSearch = ws
			if model.NativeCapabilities != nil {
				caps := *model.NativeCapabilities
				caps.WebSearch = &ws
				model.NativeCapabilities = &caps
			} else {
				model.NativeCapabilities = &registry.NativeCapabilities{WebSearch: &ws}
			}
		}
		if level := strings.TrimSpace(hints.ModelThinkingLevels[modelID]); level != "" {
			if model.Thinking == nil {
				model.Thinking = &registry.ThinkingSupport{
					Levels: []string{strings.Clone(level)},
				}
			} else if model.Thinking.Min == 0 && model.Thinking.Max == 0 && len(model.Thinking.Levels) > 0 && !slices.Contains(model.Thinking.Levels, level) {
				copyThinking := *model.Thinking
				copyThinking.Levels = append(append([]string(nil), model.Thinking.Levels...), strings.Clone(level))
				model.Thinking = &copyThinking
			}
		}
	}
	return models
}

func cloneAntigravityModelInfos(models []*ModelInfo) []*ModelInfo {
	out := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if cloned := registry.CloneModelInfo(model); cloned != nil {
			out = append(out, cloned)
		}
	}
	return out
}

// addAntigravityCatalogModelInfos publishes only descriptors from the live, authorized catalog.
func addAntigravityCatalogModelInfos(models []*ModelInfo, hints antigravityCatalog, excluded []string) []*ModelInfo {
	known := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model != nil {
			known[sdkauth.NormalizeAntigravityModelID(model.ID)] = struct{}{}
		}
	}
	groupWebSearch := hints.groupWebSearch
	for _, id := range slices.Sorted(maps.Keys(hints.CatalogModels)) {
		if _, ok := known[id]; ok {
			continue
		}
		if _, allowed := hints.ModelIDs[id]; !allowed {
			continue
		}
		if !hints.allowed(id) || coreauth.AntigravityModelExcluded(id, excluded) {
			continue
		}
		desc := hints.CatalogModels[id]
		model := &ModelInfo{ID: id, Name: id, Object: "model", Type: "antigravity", OwnedBy: "antigravity", DisplayName: desc.DisplayName, Description: desc.Description,
			ContextLength: desc.InputTokenLimit, MaxCompletionTokens: desc.OutputTokenLimit,
			SupportedInputModalities: slices.Clone(desc.InputModalities), SupportedOutputModalities: slices.Clone(desc.OutputModalities)}
		if model.DisplayName == "" {
			model.DisplayName = id
		}
		if len(desc.ThinkingLevels) != 0 {
			model.Thinking = &registry.ThinkingSupport{Levels: slices.Clone(desc.ThinkingLevels)}
		}
		if inherited, listed := groupWebSearch[id]; listed {
			if inherited {
				webSearch := true
				model.SupportsWebSearch = true
				model.NativeCapabilities = &registry.NativeCapabilities{WebSearch: &webSearch}
			}
		} else if registry.AntigravityCatalogVariantSupportsWebSearchIn(hints.static, id) {
			webSearch := true
			model.SupportsWebSearch = true
			model.NativeCapabilities = &registry.NativeCapabilities{WebSearch: &webSearch}
		}
		models = append(models, model)
	}
	return models
}

// NormalizeAntigravityThinkingWebSearch canonicalizes variant IDs without losing explicit denials.
func NormalizeAntigravityThinkingWebSearch(explicitWebSearch map[string]bool) map[string]bool {
	if len(explicitWebSearch) == 0 {
		return nil
	}
	var out map[string]bool
	for rawID, enabled := range explicitWebSearch {
		if id := sdkauth.NormalizeAntigravityModelID(rawID); id != "" {
			if out == nil {
				out = make(map[string]bool, len(explicitWebSearch))
			}
			out[id] = enabled
		}
	}
	return out
}

// AntigravityGroupWebSearch resolves group inheritance against the host snapshot.
func AntigravityGroupWebSearch(static []*ModelInfo, groups map[string]map[string]int) map[string]bool {
	if len(groups) == 0 {
		return nil
	}
	normalizedGroups := make(map[string]map[string]int, len(groups))
	candidateIDs := make(map[string]struct{})
	for group, levels := range groups {
		normGroup := sdkauth.NormalizeAntigravityModelID(group)
		if normGroup == "" || len(levels) == 0 {
			continue
		}
		normLevels := make(map[string]int, len(levels))
		for level, limit := range levels {
			if !antigravitycatalog.ValidThinkingSuffix(level) || limit < 0 {
				continue
			}
			normLevel := strings.ToLower(strings.TrimSpace(level))
			normLevels[normLevel] = limit
			if id := sdkauth.NormalizeAntigravityModelID(normGroup + "-" + normLevel); id != "" {
				candidateIDs[id] = struct{}{}
			}
		}
		if len(normLevels) > 0 {
			normalizedGroups[normGroup] = normLevels
		}
	}
	if len(candidateIDs) == 0 {
		return nil
	}
	out := make(map[string]bool, len(candidateIDs))
	for id := range candidateIDs {
		owner := ""
		for end := len(id); end > 0; {
			end = strings.LastIndexByte(id[:end], '-')
			if end <= 0 {
				break
			}
			group := id[:end]
			suffix := id[end+1:]
			if !antigravitycatalog.ValidThinkingSuffix(suffix) {
				continue
			}
			if levels, ok := normalizedGroups[group]; ok {
				if _, listed := levels[suffix]; listed {
					owner = group
					break
				}
			}
		}
		if owner == "" {
			continue
		}
		levels := normalizedGroups[owner]
		memberLevels := make([]string, 0, len(levels))
		for level := range levels {
			memberLevels = append(memberLevels, level)
		}
		out[id] = registry.AntigravityThinkingVariantSupportsWebSearchIn(static, owner, id, memberLevels...)
	}
	return out
}

func synthesizeAntigravityDeprecatedModelInfos(models []*ModelInfo, hints antigravityCatalog, excluded []string) []*ModelInfo {
	if hints.ModelIDs == nil || len(hints.DeprecatedModelReroutes) == 0 {
		return models
	}
	byID := make(map[string]*ModelInfo, len(models))
	for _, m := range models {
		if m != nil {
			byID[sdkauth.NormalizeAntigravityModelID(m.ID)] = m
		}
	}
	staticByID := make(map[string]*ModelInfo, len(hints.static))
	for _, m := range hints.static {
		if m != nil {
			staticByID[sdkauth.NormalizeAntigravityModelID(m.ID)] = m
		}
	}
	for _, oldID := range slices.Sorted(maps.Keys(hints.DeprecatedModelReroutes)) {
		normOld := sdkauth.NormalizeAntigravityModelID(oldID)
		if normOld == "" {
			continue
		}
		// A deprecated ID names a route. Only the resolved target needs a model grant.
		if _, blocked := hints.UnavailableModelIDs[normOld]; blocked {
			continue
		}
		if _, alreadyPresent := byID[normOld]; alreadyPresent {
			continue
		}
		targetID, _, ok := hints.ResolveDeprecatedModel(normOld)
		if !ok || targetID == "" {
			continue
		}
		normTarget := sdkauth.NormalizeAntigravityModelID(targetID)
		if coreauth.AntigravityModelExcluded(normTarget, excluded) || coreauth.AntigravityModelExcluded(normOld, excluded) {
			continue
		}
		if _, targetAvailable := hints.ModelIDs[normTarget]; !targetAvailable || !hints.allowed(normTarget) {
			continue
		}
		_, wsTarget := hints.WebSearchModelIDs[normTarget]
		_, wsOld := hints.WebSearchModelIDs[normOld]
		hasWS := wsTarget || wsOld
		var created *ModelInfo
		if base := byID[normTarget]; base != nil {
			created = registry.CloneModelInfo(base)
		} else if staticTarget := staticByID[normTarget]; staticTarget != nil {
			created = registry.CloneModelInfo(staticTarget)
		} else if staticOld := staticByID[normOld]; staticOld != nil {
			created = registry.CloneModelInfo(staticOld)
		} else {
			continue
		}
		created.ID = normOld
		created.Name = normOld
		created.SourceModelID = normTarget
		if created.DisplayName != "" {
			created.DisplayName = normOld
		}
		if hasWS {
			created.SupportsWebSearch = true
		}
		models = append(models, created)
		byID[normOld] = created
	}
	return models
}

type antigravityBareGeminiFamilyCandidate struct {
	base         *ModelInfo
	basePriority int
	levels       map[string]struct{}
}

var antigravityVariantDisplaySuffixes = [...]string{
	" (Minimal)",
	" (Low)",
	" (Medium)",
	" (High)",
	" (XHigh)",
	" (Extra High)",
	" (Max)",
	" (Tiered)",
}

func stripAntigravityVariantDisplaySuffix(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	for _, suffix := range antigravityVariantDisplaySuffixes {
		if strings.HasSuffix(lower, strings.ToLower(suffix)) {
			return strings.TrimSpace(trimmed[:len(trimmed)-len(suffix)])
		}
	}
	return trimmed
}

func explicitOAuthAliasTargets(aliases []config.OAuthModelAlias) map[string]struct{} {
	var reserved map[string]struct{}
	for _, entry := range aliases {
		alias := sdkauth.NormalizeAntigravityModelID(entry.Alias)
		name := sdkauth.NormalizeAntigravityModelID(entry.Name)
		if alias == "" || alias == name {
			continue
		}
		if reserved == nil {
			reserved = make(map[string]struct{}, len(aliases))
		}
		reserved[alias] = struct{}{}
	}
	return reserved
}

// synthesizeAntigravityBareGeminiFamilyModels publishes bare Gemini family IDs
// (for example "gemini-4-neon" from "gemini-4-neon-low|medium|high|xhigh", or
// "gemini-3.8-flash" from "gemini-3.8-flash-tiered") so Gemini-API clients such
// as agy that strip effort suffixes and send thinkingConfig.thinkingLevel can
// route natively without manual oauth.model-alias entries.
func synthesizeAntigravityBareGeminiFamilyModels(models []*ModelInfo, hints antigravityCatalog, excluded []string, reservedAliases map[string]struct{}) []*ModelInfo {
	// Only synthesize bare Gemini families when the account has an authoritative
	// catalog (live or persisted); without hints.ModelIDs runtime selection has
	// no credential snapshot to resolve bare IDs to concrete variants.
	if len(hints.ModelIDs) == 0 {
		return models
	}
	existing := make(map[string]struct{}, len(models))
	for _, m := range models {
		if m != nil {
			if norm := sdkauth.NormalizeAntigravityModelID(m.ID); norm != "" {
				existing[norm] = struct{}{}
			}
		}
	}
	var normalizedGroups map[string]map[string]int
	if len(hints.ThinkingGroups) > 0 {
		normalizedGroups = make(map[string]map[string]int, len(hints.ThinkingGroups))
		for group, levels := range hints.ThinkingGroups {
			normGroup := sdkauth.NormalizeAntigravityModelID(group)
			if normGroup == "" {
				continue
			}
			normLevels := normalizedGroups[normGroup]
			if normLevels == nil {
				normLevels = make(map[string]int, len(levels))
				normalizedGroups[normGroup] = normLevels
			}
			for lvl, limit := range levels {
				normLevels[strings.ToLower(strings.TrimSpace(lvl))] = limit
			}
		}
	}
	families := make(map[string]*antigravityBareGeminiFamilyCandidate)
	addCandidate := func(normID string, base *ModelInfo) {
		family, variant, ok := antigravitycatalog.BareGeminiFamilyID(normID)
		if !ok {
			return
		}
		if _, alreadyPresent := existing[family]; alreadyPresent {
			return
		}
		if _, reserved := reservedAliases[family]; reserved {
			return
		}
		if _, blocked := hints.UnavailableModelIDs[family]; blocked {
			return
		}
		if coreauth.AntigravityModelExcluded(family, excluded) {
			return
		}
		if groupLevels, hasGroup := normalizedGroups[family]; hasGroup {
			// Mirror runtime ThinkingGroups eligibility: undeclared or zero-limit
			// members cannot serve as bare-family switch targets.
			if limit, listed := groupLevels[variant]; !listed || limit <= 0 {
				return
			}
		}
		priority := antigravitycatalog.BareGeminiVariantPriority(variant)
		if priority < 0 {
			return
		}
		cand := families[family]
		if cand == nil {
			cand = &antigravityBareGeminiFamilyCandidate{
				base:         base,
				basePriority: priority,
			}
			families[family] = cand
		} else if priority < cand.basePriority {
			cand.base = base
			cand.basePriority = priority
		}
		if variant != "tiered" {
			if cand.levels == nil {
				cand.levels = make(map[string]struct{})
			}
			cand.levels[variant] = struct{}{}
		}
	}
	for _, m := range models {
		if m == nil {
			continue
		}
		normID := sdkauth.NormalizeAntigravityModelID(m.ID)
		if normID == "" {
			continue
		}
		// Only synthesize bare families from variants genuinely present in the
		// account catalog, never from synthetic deprecated-reroute aliases.
		if _, present := hints.ModelIDs[normID]; !present {
			continue
		}
		addCandidate(normID, m)
	}
	// On persisted cold-start (no live catalog descriptors yet), dynamic suffixed
	// Gemini IDs may only exist in hints.ModelIDs. Synthesize minimal family models
	// so registration matches persisted runtime resolution.
	if len(hints.CatalogModels) == 0 && len(hints.ModelIDs) > 0 {
		groupWebSearch := hints.groupWebSearch
		explicitWS := hints.explicitWebSearch
		for _, id := range slices.Sorted(maps.Keys(hints.ModelIDs)) {
			normID := sdkauth.NormalizeAntigravityModelID(id)
			if normID == "" {
				continue
			}
			if _, alreadyModel := existing[normID]; alreadyModel {
				continue
			}
			if _, denied := hints.UnavailableModelIDs[normID]; denied || coreauth.AntigravityModelExcluded(normID, excluded) {
				continue
			}
			if _, _, ok := antigravitycatalog.BareGeminiFamilyID(normID); !ok {
				continue
			}
			placeholder := &ModelInfo{
				ID:          normID,
				Name:        normID,
				Object:      "model",
				Type:        "antigravity",
				OwnedBy:     "antigravity",
				DisplayName: normID,
			}
			ws := false
			if explicit, hasExplicit := explicitWS[normID]; hasExplicit {
				ws = explicit
			} else if _, hasWS := hints.WebSearchModelIDs[normID]; hasWS {
				ws = true
			} else if inherited, hasGroup := groupWebSearch[normID]; hasGroup {
				ws = inherited
			} else if registry.AntigravityModelOrVariantSupportsWebSearchIn(hints.static, normID) {
				ws = true
			}
			if ws {
				placeholder.SupportsWebSearch = true
				placeholder.NativeCapabilities = &registry.NativeCapabilities{WebSearch: &ws}
			}
			addCandidate(normID, placeholder)
		}
	}
	if len(families) == 0 {
		return models
	}
	levelOrder := antigravitycatalog.CanonicalThinkingLevelOrder()
	for _, family := range slices.Sorted(maps.Keys(families)) {
		cand := families[family]
		if cand == nil || cand.base == nil {
			continue
		}
		created := registry.CloneModelInfo(cand.base)
		created.ID = family
		created.Name = family
		created.SourceModelID = ""
		created.MetadataModelID = ""
		created.OAuthAlias = ""
		created.OAuthAliasSource = ""
		if strings.EqualFold(strings.TrimSpace(created.DisplayName), strings.TrimSpace(cand.base.ID)) {
			created.DisplayName = family
		} else if displayName := stripAntigravityVariantDisplaySuffix(created.DisplayName); displayName != "" {
			created.DisplayName = displayName
		} else {
			created.DisplayName = family
		}
		if strings.EqualFold(strings.TrimSpace(created.Description), strings.TrimSpace(cand.base.ID)) {
			created.Description = family
		} else if desc := stripAntigravityVariantDisplaySuffix(created.Description); desc != "" {
			created.Description = desc
		}
		if len(cand.levels) > 0 {
			orderedLevels := make([]string, 0, len(cand.levels))
			for _, lvl := range levelOrder {
				if _, has := cand.levels[lvl]; has {
					orderedLevels = append(orderedLevels, lvl)
				}
			}
			if created.Thinking == nil {
				created.Thinking = &registry.ThinkingSupport{Levels: orderedLevels}
			} else {
				created.Thinking.Levels = orderedLevels
			}
		}
		models = append(models, created)
	}
	return models
}

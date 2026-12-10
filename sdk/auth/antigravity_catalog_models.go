package auth

import (
	"maps"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

func validAntigravityCatalogID(id string) bool {
	if id == "" {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func unavailableAntigravityCatalogModel(node ojson.Result) bool {
	for _, key := range []string{"disabled", "isInternal", "is_internal", "internal", "internalOnly", "internal_only"} {
		if v := node.Get(key); v.Exists() && v.Type != ojson.Null && v.Type != ojson.False {
			return true
		}
	}
	for _, key := range []string{"authorized", "available", "enabled", "isEnabled", "is_enabled", "public", "isPublic", "is_public"} {
		if v := node.Get(key); v.Exists() && v.Type != ojson.Null && v.Type != ojson.True {
			return true
		}
	}
	if visibility := strings.ToUpper(strings.TrimSpace(node.Get("visibility").Str)); visibility != "" && visibility != "PUBLIC" && visibility != "AUTHORIZED" {
		return true
	}
	return false
}

func parseAntigravityCatalogModel(node ojson.Result) AntigravityCatalogModel {
	in, _ := parseOptionalOJSONInt64Field(node, "maxTokens", "max_tokens")
	out, _ := parseOptionalOJSONInt64Field(node, "maxOutputTokens", "max_output_tokens")
	m := AntigravityCatalogModel{
		DisplayName:     catalogText(firstOJSONString(node, "displayName", "display_name")),
		Description:     catalogText(node.Get("description").Str),
		InputTokenLimit: catalogLimit(in), OutputTokenLimit: catalogLimit(out),
	}
	firstAntigravityField(node, "supportedMimeTypes", "supported_mime_types").ForEach(func(k, v ojson.Result) bool {
		if v.Type == ojson.True {
			m.InputModalities = addCatalogMIME(m.InputModalities, k.Str)
		}
		return true
	})
	slices.Sort(m.InputModalities)
	return m
}

func catalogText(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 4096 {
		return ""
	}
	return strings.Clone(s)
}

func catalogLimit(n int64) int {
	if n <= 0 || n > 1<<31-1 {
		return 0
	}
	return int(n)
}

func addCatalogMIME(modalities []string, mime string) []string {
	kind, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(mime)), "/")
	switch kind {
	case "image", "audio", "video", "text":
	case "application":
		if !strings.EqualFold(strings.TrimSpace(mime), "application/pdf") {
			return modalities
		}
		kind = "document"
	default:
		return modalities
	}
	if !slices.Contains(modalities, kind) {
		return append(modalities, kind)
	}
	return modalities
}

func firstAntigravityField(node ojson.Result, camel, snake string) ojson.Result {
	if v := node.Get(camel); v.Exists() && v.Type != ojson.Null {
		return v
	}
	return node.Get(snake)
}

func catalogModelFromAICode(model AICodeConfigModel) AntigravityCatalogModel {
	m := AntigravityCatalogModel{
		DisplayName: catalogText(model.DisplayName), Description: catalogText(model.Description),
		InputTokenLimit: catalogLimit(int64(model.InputTokenLimit)), OutputTokenLimit: catalogLimit(int64(model.OutputTokenLimit)),
	}
	if m.OutputTokenLimit == 0 && model.GenerationConfig != nil {
		m.OutputTokenLimit = catalogLimit(int64(model.GenerationConfig.MaxOutputTokens))
	}
	for _, mime := range model.AgySupportedMimeTypes {
		m.InputModalities = addCatalogMIME(m.InputModalities, mime)
	}
	for _, feat := range model.SupportedFeatures {
		switch feat {
		case "IMAGE_INPUT":
			m.InputModalities = addCatalogMIME(m.InputModalities, "image/*")
		case "AUDIO_INPUT":
			m.InputModalities = addCatalogMIME(m.InputModalities, "audio/*")
		case "VIDEO_INPUT":
			m.InputModalities = addCatalogMIME(m.InputModalities, "video/*")
		case "DOCUMENT_INPUT":
			m.InputModalities = addCatalogMIME(m.InputModalities, "application/pdf")
		case "IMAGE_OUTPUT":
			m.OutputModalities = addCatalogMIME(m.OutputModalities, "image/*")
		case "AUDIO_OUTPUT":
			m.OutputModalities = addCatalogMIME(m.OutputModalities, "audio/*")
		}
	}
	for _, s := range model.SupportedThinkingLevels {
		// These names have already been decoded using the v1alpha enum table.
		if s != "" && s[0] >= '0' && s[0] <= '9' {
			continue
		}
		if level := NormalizeAntigravityThinkingLevel(s); level != "" && !slices.Contains(m.ThinkingLevels, level) {
			m.ThinkingLevels = append(m.ThinkingLevels, level)
		}
	}
	return m
}

func fillCatalogModel(dst, src AntigravityCatalogModel) AntigravityCatalogModel {
	if dst.DisplayName == "" {
		dst.DisplayName = src.DisplayName
	}
	if dst.Description == "" {
		dst.Description = src.Description
	}
	if dst.InputTokenLimit == 0 {
		dst.InputTokenLimit = src.InputTokenLimit
	}
	if dst.OutputTokenLimit == 0 {
		dst.OutputTokenLimit = src.OutputTokenLimit
	}
	if len(dst.InputModalities) == 0 {
		dst.InputModalities = src.InputModalities
	}
	if len(dst.OutputModalities) == 0 {
		dst.OutputModalities = src.OutputModalities
	}
	if len(dst.ThinkingLevels) == 0 {
		dst.ThinkingLevels = src.ThinkingLevels
	}
	return dst
}

func parseAICodeCatalogGenerationConfig(node ojson.Result) (*AICodeCatalogGenerationConfig, bool) {
	if !node.IsObject() {
		return nil, false
	}
	limit, _, okLimit := parseAICodeProtoFieldPair(node, "maxOutputTokens", "max_output_tokens", parseOJSONInt32)
	thinking, _, okThinking := parseAICodeProtoFieldPair(node, "thinkingConfig", "thinking_config", func(n ojson.Result) (AICodeCatalogGenerationConfig, bool) {
		if !n.IsObject() {
			return AICodeCatalogGenerationConfig{}, false
		}
		var out AICodeCatalogGenerationConfig
		budget, hasBudget, okBudget := parseAICodeProtoFieldPair(n, "thinkingBudget", "thinking_budget", parseOJSONInt32)
		include, hasInclude, okInclude := parseAICodeProtoFieldPair(n, "includeThoughts", "include_thoughts", parseOJSONBoolValue)
		level, _, okLevel := parseAICodeProtoFieldPair(n, "thinkingLevel", "thinking_level", func(v ojson.Result) (string, bool) {
			return parseOJSONEnumValue(v, canonicalizeAICodeThinkingLevelEnum)
		})
		if hasBudget {
			out.ThinkingBudget = &budget
		}
		if hasInclude {
			out.IncludeThoughts = &include
		}
		if level != "" && !(level[0] >= '0' && level[0] <= '9') {
			out.ThinkingLevel = NormalizeAntigravityThinkingLevel(level)
		}
		return out, okBudget && okInclude && okLevel
	})
	thinking.MaxOutputTokens = int(limit)
	return &thinking, okLimit && okThinking
}

func aicodeCatalogModelID(model AICodeConfigModel) string {
	if id := NormalizeAntigravityModelID(model.ModelID); id != "" {
		return id
	}
	return NormalizeAntigravityModelID(strings.TrimPrefix(strings.TrimSpace(model.Name), "models/"))
}

func aicodeCatalogDenials(cfg *AICodeConfigResponse) (map[string]struct{}, map[string]struct{}) {
	ids, names := make(map[string]struct{}), make(map[string]struct{})
	denyModel := func(model AICodeConfigModel) {
		if id := aicodeCatalogModelID(model); id != "" {
			ids[id] = struct{}{}
		}
	}
	for _, m := range cfg.AvailableModels {
		if m.Disabled || m.Unavailable {
			denyModel(m)
		}
	}
	for _, exp := range cfg.AvailableExperiences {
		if exp.Disabled || exp.Model.Disabled || exp.Model.Unavailable {
			denyModel(exp.Model)
			if name := strings.TrimSpace(exp.Name); name != "" {
				names[name] = struct{}{}
			}
		}
	}
	return ids, names
}

func aicodeCatalogExplicitlyUnavailable(cfg *AICodeConfigResponse) bool {
	if cfg == nil || len(cfg.AvailableModels)+len(cfg.AvailableExperiences) == 0 {
		return false
	}
	denied, _ := aicodeCatalogDenials(cfg)
	isDenied := func(model AICodeConfigModel) bool {
		id := aicodeCatalogModelID(model)
		_, blocked := denied[id]
		return blocked && validAntigravityCatalogID(id)
	}
	for _, model := range cfg.AvailableModels {
		if !isDenied(model) {
			return false
		}
	}
	for _, exp := range cfg.AvailableExperiences {
		if !isDenied(exp.Model) {
			return false
		}
	}
	return true
}

func aicodeExperienceIndex(experiences []AICodeExperience, denied map[string]struct{}) map[string]string {
	out := make(map[string]string)
	for pass := 0; pass < 3; pass++ {
		for _, exp := range experiences {
			id, name := aicodeCatalogModelID(exp.Model), strings.TrimSpace(exp.Name)
			if _, blocked := denied[id]; blocked || exp.Disabled || exp.Model.Disabled || exp.Model.Unavailable || name == "" {
				continue
			}
			var keys []string
			switch pass {
			case 0:
				keys = []string{id}
			case 1:
				keys = []string{strings.TrimPrefix(strings.TrimSpace(exp.Model.Name), "models/")}
			case 2:
				keys = []string{exp.Model.BaseModelID, exp.ClientModelEnumName}
			}
			for _, key := range keys {
				id := NormalizeAntigravityModelID(key)
				if _, blocked := denied[id]; !blocked && id != "" && out[id] == "" {
					out[id] = strings.Clone(name)
				}
			}
		}
	}
	return out
}

func mergeAICodeThinkingGroups(out *AntigravityModelCapabilityHints, cfg *AICodeConfigResponse) {
	add := func(group, level string) {
		variant := group + "-" + level
		if group == "" || level == "" || out.ModelEnums[variant] == "" || out.CatalogModels[variant].OutputTokenLimit <= 0 {
			return
		}
		if out.ThinkingGroups == nil {
			out.ThinkingGroups = make(map[string]map[string]int)
		}
		if out.ThinkingGroups[group] == nil {
			out.ThinkingGroups[group] = make(map[string]int)
		}
		out.ThinkingGroups[group][level] = out.CatalogModels[variant].OutputTokenLimit
		if _, supports := out.WebSearchModelIDs[variant]; supports {
			if out.ThinkingWebSearch == nil {
				out.ThinkingWebSearch = make(map[string]bool)
			}
			out.ThinkingWebSearch[variant] = true
		}
	}
	visit := func(model AICodeConfigModel) {
		id := aicodeCatalogModelID(model)
		if _, ok := out.CatalogModels[id]; !ok {
			return
		}
		for _, level := range out.CatalogModels[id].ThinkingLevels {
			add(id, level)
		}
		group := NormalizeAntigravityModelID(model.BaseModelID)
		if group == "" {
			return
		}
		if suffix, ok := strings.CutPrefix(id, group+"-"); ok {
			if level := NormalizeAntigravityThinkingLevel(suffix); level == suffix {
				add(group, level)
			}
		}
	}
	for _, model := range cfg.AvailableModels {
		visit(model)
	}
	for _, exp := range cfg.AvailableExperiences {
		visit(exp.Model)
	}
}

// aicodeFamilyInputsObserved is deliberately stricter than the execution fallback:
// a base ID alone cannot establish that a word in the member's ID is a level.
func aicodeFamilyInputsObserved(cfg *AICodeConfigResponse, out AntigravityModelCapabilityHints) bool {
	observed, consistent := false, true
	type member struct{ group, level string }
	declared := make(map[member]bool)
	supported := make(map[string]map[string]bool)
	bases, levels, enums := map[string]string{}, map[string]string{}, map[string]string{}
	record := func(values map[string]string, id, value string) {
		if value == "" {
			return
		}
		if prior := values[id]; prior != "" && prior != value {
			consistent = false
		}
		values[id] = value
	}
	visit := func(m AICodeConfigModel, enum string) {
		id := aicodeCatalogModelID(m)
		if _, denied := out.UnavailableModelIDs[id]; denied {
			return
		}
		if !validAntigravityCatalogID(id) {
			consistent = false
			return
		}
		if !strings.HasPrefix(id, "gemini-") {
			return
		}
		base := NormalizeAntigravityModelID(m.BaseModelID)
		record(bases, id, base)
		record(enums, id, strings.TrimSpace(enum))
		if m.hasSupportedThinkingLevels || len(m.SupportedThinkingLevels) > 0 {
			set := make(map[string]bool, len(m.SupportedThinkingLevels))
			for _, raw := range m.SupportedThinkingLevels {
				level := NormalizeAntigravityThinkingLevel(raw)
				if level == "" {
					consistent = false
					continue
				}
				set[level] = true
				declared[member{id, level}] = true
			}
			// Only compare present fields: omitted is unknown; explicit [] is a declaration.
			if prior, exists := supported[id]; exists && !maps.Equal(prior, set) {
				consistent = false
			}
			supported[id] = set
			observed = true
		}
		if m.GenerationConfig != nil {
			record(levels, id, m.GenerationConfig.ThinkingLevel)
		}
	}
	for _, m := range cfg.AvailableModels {
		visit(m, m.ClientModelEnumName)
	}
	for _, e := range cfg.AvailableExperiences {
		visit(e.Model, e.ClientModelEnumName)
	}
	for id, base := range bases {
		if base == id {
			continue
		}
		if level := levels[id]; level != "" && id == base+"-"+level {
			observed = true
			declared[member{base, level}] = true
		} else if suffix, hasBase := strings.CutPrefix(id, base+"-"); level != "" || (hasBase && !declared[member{base, suffix}]) {
			consistent = false
		}
	}
	// A descriptor can advertise levels on a single variable-level model. It
	// creates no concrete sibling unless that ID actually exists in the catalog.
	for m := range declared {
		id := m.group + "-" + m.level
		if _, offered := out.ModelIDs[id]; offered && (out.ModelEnums[id] == "" || out.CatalogModels[id].OutputTokenLimit <= 0 || out.ThinkingGroups[m.group][m.level] <= 0) {
			consistent = false
		}
	}
	for group, variants := range out.ThinkingGroups {
		if strings.HasPrefix(group, "gemini-") {
			for level := range variants {
				if !declared[member{group, level}] {
					consistent = false
				}
			}
		}
	}
	return observed && consistent
}

// parseCatalogEnum deliberately rejects values from other enum domains.
func parseCatalogEnum(v ojson.Result, values ...string) string {
	if n, ok := parseOJSONInt64(v); ok && n >= 0 && n < int64(len(values)) {
		return values[n]
	}
	if name := strings.TrimSpace(v.Str); slices.Contains(values, name) {
		return name
	}
	return ""
}

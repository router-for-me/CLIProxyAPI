package registry

import "strings"

// kiroModelDefinitions is the built-in Kiro catalog used when a credential has
// no ListAvailableModels snapshot. IDs are Kiro's own (dotted versions).
var kiroModelDefinitions = []*ModelInfo{
	kiroModel("auto", "Auto (Kiro)", nil),
	kiroModel("claude-opus-5", "Claude Opus 5 (Kiro)", kiroClaudeEffort()),
	kiroModel("claude-sonnet-5", "Claude Sonnet 5 (Kiro)", kiroClaudeEffort()),
	kiroModel("claude-opus-4.6", "Claude Opus 4.6 (Kiro)", kiroClaudeEffort()),
	kiroModel("claude-sonnet-4.6", "Claude Sonnet 4.6 (Kiro)", kiroClaudeEffort()),
	kiroModel("claude-opus-4.5", "Claude Opus 4.5 (Kiro)", kiroClaudeEffort()),
	kiroModel("claude-sonnet-4.5", "Claude Sonnet 4.5 (Kiro)", kiroClaudeEffort()),
	kiroModel("claude-sonnet-4", "Claude Sonnet 4 (Kiro)", kiroClaudeEffort()),
	kiroModel("claude-haiku-4.5", "Claude Haiku 4.5 (Kiro)", &ThinkingSupport{Min: 1024, Max: 32000, ZeroAllowed: true}),
	kiroModel("gpt-5.6-sol", "GPT-5.6 Sol (Kiro)", &ThinkingSupport{Levels: []string{"low", "medium", "high", "xhigh", "max"}}),
}

func kiroClaudeEffort() *ThinkingSupport {
	return &ThinkingSupport{Levels: []string{"low", "medium", "high", "max"}}
}

func kiroModel(id, name string, thinking *ThinkingSupport) *ModelInfo {
	return &ModelInfo{
		ID:                        id,
		Object:                    "model",
		OwnedBy:                   "kiro",
		Type:                      "kiro",
		DisplayName:               name,
		ContextLength:             200000,
		MaxCompletionTokens:       64000,
		InputTokenLimit:           200000,
		OutputTokenLimit:          64000,
		SupportedInputModalities:  []string{"TEXT", "IMAGE"},
		SupportedOutputModalities: []string{"TEXT"},
		Thinking:                  thinking,
	}
}

// GetKiroModels returns the built-in Kiro model definitions.
func GetKiroModels() []*ModelInfo {
	return cloneModelInfos(kiroModelDefinitions)
}

// KiroModelsFromCatalog maps a credential's live catalog entries onto model
// definitions, reusing built-in capabilities for known IDs.
func KiroModelsFromCatalog(ids, names []string) []*ModelInfo {
	out := make([]*ModelInfo, 0, len(ids))
	for i, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		var model *ModelInfo
		if known := findStaticModel(kiroModelDefinitions, id); known != nil {
			model = cloneModelInfo(known)
		} else {
			model = kiroModel(id, id+" (Kiro)", nil)
			if strings.HasPrefix(id, "claude-") && !strings.Contains(id, "haiku") {
				model.Thinking = kiroClaudeEffort()
			}
		}
		if i < len(names) && strings.TrimSpace(names[i]) != "" {
			model.DisplayName = strings.TrimSpace(names[i]) + " (Kiro)"
		}
		out = append(out, model)
	}
	return out
}

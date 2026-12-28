// Package publication builds model routes from host-provided catalog snapshots.
package publication

import (
	"strings"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/modelconfig"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/metadata"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// ModelInfo is a catalog entry, independent of any host's registry.
type ModelInfo = metadata.ModelInfo

// MatchesExcludedModel tests both a public route and its upstream ID against
// normalized patterns returned by config.NormalizeExcludedModels.
func MatchesExcludedModel(patterns []string, publicID, sourceID string) bool {
	publicID = strings.ToLower(strings.TrimSpace(publicID))
	sourceID = strings.ToLower(strings.TrimSpace(sourceID))
	for _, pattern := range patterns {
		if modelconfig.MatchExcludedModelPattern(pattern, publicID) || (sourceID != "" && sourceID != publicID && modelconfig.MatchExcludedModelPattern(pattern, sourceID)) {
			return true
		}
	}
	return false
}

// ApplyExcludedModels filters routes without mutating the input models.
func ApplyExcludedModels(models []*ModelInfo, excluded []string) []*ModelInfo {
	if len(models) == 0 || len(excluded) == 0 {
		return models
	}
	patterns := config.NormalizeExcludedModels(excluded)
	if len(patterns) == 0 {
		return models
	}
	filtered := make([]*ModelInfo, 0, len(models))
	for _, m := range models {
		if m != nil && !MatchesExcludedModel(patterns, m.ID, m.SourceModelID) {
			filtered = append(filtered, m)
		}
	}
	return filtered
}

// ApplyModelPrefixes publishes credential-prefixed copies without shadowing explicit routes.
func ApplyModelPrefixes(models []*ModelInfo, prefix string, forceModelPrefix bool) []*ModelInfo {
	trimmedPrefix := strings.TrimSpace(prefix)
	if trimmedPrefix == "" || len(models) == 0 {
		return models
	}

	// A published name can already contain the credential prefix. Preserve
	// that route when an optional prefixed copy would have the same name.
	explicitNames := make(map[string]struct{})
	if !forceModelPrefix {
		for _, model := range models {
			if model != nil && model.SourceModelID != "" {
				explicitNames[strings.TrimSpace(model.ID)] = struct{}{}
			}
		}
	}

	out := make([]*ModelInfo, 0, len(models)*2)
	seen := make(map[string]struct{}, len(models)*2)

	addModel := func(model *ModelInfo) {
		if model == nil {
			return
		}
		id := strings.TrimSpace(model.ID)
		if id == "" {
			return
		}
		if _, exists := seen[id]; exists {
			return
		}
		seen[id] = struct{}{}
		out = append(out, model)
	}

	for _, model := range models {
		if model == nil {
			continue
		}
		baseID := strings.TrimSpace(model.ID)
		if baseID == "" {
			continue
		}
		if !forceModelPrefix || trimmedPrefix == baseID {
			addModel(model)
		}
		prefixedID := trimmedPrefix + "/" + baseID
		if _, exists := explicitNames[prefixedID]; exists {
			continue
		}
		clone := registry.CloneModelInfo(model)
		clone.ID = prefixedID
		if clone.MetadataModelID == "" {
			clone.MetadataModelID = baseID
		}
		if clone.Name != "" {
			clone.Name = rewriteModelInfoName(clone.Name, baseID, clone.ID)
		}
		addModel(clone)
	}
	return out
}

func rewriteModelInfoName(name, oldID, newID string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return name
	}
	oldID = strings.TrimSpace(oldID)
	newID = strings.TrimSpace(newID)
	if oldID == "" || newID == "" {
		return name
	}
	if oldID == newID {
		return name
	}
	if strings.EqualFold(trimmed, oldID) {
		return newID
	}
	if strings.HasSuffix(trimmed, "/"+oldID) {
		prefix := strings.TrimSuffix(trimmed, oldID)
		return prefix + newID
	}
	if trimmed == "models/"+oldID {
		return "models/" + newID
	}
	return name
}

// ApplyOAuthAliases publishes resolved aliases and preserves their original IDs.
func ApplyOAuthAliases(aliases []config.OAuthModelAlias, models []*ModelInfo) []*ModelInfo {
	return coreauth.PublishOAuthAliases(aliases, models, func(m *ModelInfo) string { return m.ID }, func(model *ModelInfo, id string, entry config.OAuthModelAlias) *ModelInfo {
		mappedID := entry.Alias
		clone := registry.CloneModelInfo(model)
		clone.ID = mappedID
		clone.OAuthAlias = mappedID
		clone.OAuthAliasSource = id
		if clone.MetadataModelID == "" {
			clone.MetadataModelID = id
		}
		if entry.DisplayName != "" {
			clone.DisplayName = entry.DisplayName
		}
		if clone.Name != "" {
			clone.Name = rewriteModelInfoName(clone.Name, id, mappedID)
		}
		return clone
	})
}

// ApplyOAuthSettings matches aliases before native names, including source IDs.
func ApplyOAuthSettings(settings []config.OAuthModelSetting, models []*ModelInfo) []*ModelInfo {
	if len(settings) == 0 || len(models) == 0 {
		return models
	}
	out := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		setting := internalconfig.ResolveOAuthModelSetting(settings, model.ID, model.MetadataModelID, model.Name, model.SourceModelID)
		if setting != nil && setting.MaxContextLength > 0 {
			clone := registry.CloneModelInfo(model)
			clone.ContextLength = setting.MaxContextLength
			clone.MaxContextLength = setting.MaxContextLength
			out = append(out, clone)
		} else {
			out = append(out, model)
		}
	}
	return out
}

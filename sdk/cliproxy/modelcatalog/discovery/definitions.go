package discovery

import (
	"slices"
	"sort"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/metadata"
)

// ModelInfo describes a published model.
type ModelInfo = metadata.ModelInfo

// Catalog is a host's catalog of one provider, as one credential sees it.
type Catalog struct {
	// Listed holds the models the catalog lists for the credential.
	Listed []*ModelInfo
	// Shared holds the definitions other credentials of the provider use, by
	// model ID. A discovered model found here keeps that definition, for hosts
	// that hold one definition per model and provider.
	Shared map[string]*ModelInfo
}

// SharedDefinitions indexes catalog sections by model ID. The first section that
// lists a model defines it.
func SharedDefinitions(sections ...[]*ModelInfo) map[string]*ModelInfo {
	definitions := make(map[string]*ModelInfo)
	for _, section := range sections {
		for _, model := range section {
			if model == nil {
				continue
			}
			if _, seen := definitions[model.ID]; !seen {
				definitions[model.ID] = model
			}
		}
	}
	return definitions
}

// Additions builds definitions, ordered by ID, for the discovered models that
// the catalog does not list for a credential on the given plan. Models offered
// only on other plans are left out; an unknown plan leaves out none. The result
// shares nothing with the catalog.
func Additions(provider, plan string, discovered []Model, catalog Catalog) []*ModelInfo {
	known := modelIDs(catalog.Listed)
	var additions []*ModelInfo
	for _, model := range discovered {
		if _, listed := known[model.ID]; listed {
			continue
		}
		if plan != "" && len(model.Plans) > 0 && !slices.Contains(model.Plans, plan) {
			continue
		}
		known[model.ID] = struct{}{}
		if shared := catalog.Shared[model.ID]; shared != nil {
			additions = append(additions, registry.CloneModelInfo(shared))
			continue
		}
		additions = append(additions, define(provider, model, catalog.Listed))
	}
	sort.Slice(additions, func(i, j int) bool { return additions[i].ID < additions[j].ID })
	return additions
}

// Merge appends copies of the additions that catalog.Listed does not carry to
// it. The catalog always wins, including where it has come to list a model, or
// has changed it, since the additions were built: an addition that
// catalog.Shared defines takes that current definition.
func Merge(additions []*ModelInfo, catalog Catalog) []*ModelInfo {
	models := slices.Clip(catalog.Listed)
	known := modelIDs(models)
	for _, addition := range additions {
		if addition == nil {
			continue
		}
		if _, listed := known[addition.ID]; listed {
			continue
		}
		if shared := catalog.Shared[addition.ID]; shared != nil {
			addition = shared
		}
		models = append(models, registry.CloneModelInfo(addition))
	}
	return models
}

func modelIDs(models []*ModelInfo) map[string]struct{} {
	ids := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model != nil {
			ids[model.ID] = struct{}{}
		}
	}
	return ids
}

// define builds the definition of a model the catalog does not list. It starts
// from a copy of the listed model with the closest name, which carries the
// capability metadata the provider list does not report, and takes what the
// provider does report.
func define(provider string, model Model, listed []*ModelInfo) *ModelInfo {
	info := registry.CloneModelInfo(closest(model.ID, listed))
	if info == nil {
		info = &ModelInfo{Object: "model", OwnedBy: "openai", Type: "openai"}
		if provider == "claude" {
			info.OwnedBy, info.Type = "anthropic", "claude"
		}
	}
	info.ID = model.ID
	info.SourceModelID = ""
	info.MetadataModelID = ""
	info.Name = ""
	info.Version = ""
	info.DisplayName = model.DisplayName
	if info.DisplayName == "" {
		info.DisplayName = model.ID
	}
	info.Description = model.Description
	if model.Created > 0 {
		info.Created = model.Created
	}
	if model.ContextLength > 0 {
		info.ContextLength = model.ContextLength
	}
	if model.MaxCompletionTokens > 0 {
		info.MaxCompletionTokens = model.MaxCompletionTokens
	}
	if len(model.ThinkingLevels) > 0 || len(model.ThinkingModes) > 0 {
		if info.Thinking == nil {
			info.Thinking = &metadata.ThinkingSupport{}
		}
		if len(model.ThinkingLevels) > 0 {
			info.Thinking.Levels = slices.Clone(model.ThinkingLevels)
		}
		info.Thinking.Modes = slices.Clone(model.ThinkingModes)
	}
	info.SupportConfigurationUpdate = model.SupportsEffortUpdates
	if len(model.InputModalities) > 0 {
		info.SupportedInputModalities = slices.Clone(model.InputModalities)
	}
	return info
}

// closest returns the model sharing the longest name prefix with id, preferring
// the newest among equals, or nil when none shares any.
func closest(id string, models []*ModelInfo) *ModelInfo {
	var found *ModelInfo
	longest := 0
	for _, candidate := range models {
		if candidate == nil {
			continue
		}
		shared := sharedPrefixLength(id, candidate.ID)
		if shared > longest || (shared == longest && found != nil && candidate.Created > found.Created) {
			found, longest = candidate, shared
		}
	}
	return found
}

func sharedPrefixLength(a, b string) int {
	limit := min(len(a), len(b))
	for i := 0; i < limit; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return limit
}

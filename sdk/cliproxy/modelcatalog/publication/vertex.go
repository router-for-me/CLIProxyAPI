package publication

import (
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/metadata"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// ApplyVertexCapabilities resolves publisher and reasoning defaults for configured
// models. The model's OpenAPI flag takes precedence over the credential default.
func ApplyVertexCapabilities(models []*ModelInfo, entry *config.VertexCompatKey) {
	if entry == nil {
		return
	}
	for _, info := range models {
		if info == nil {
			continue
		}
		for _, configured := range entry.Models {
			name := strings.TrimSpace(configured.Name)
			id := strings.TrimSpace(configured.Alias)
			if id == "" {
				id = name
			}
			if !strings.EqualFold(info.ID, id) {
				continue
			}
			if publisher, model, ok := strings.Cut(helps.NormalizeVertexOpenAPIModel(name), "/"); ok && strings.TrimSpace(publisher) != "" && strings.TrimSpace(model) != "" && !strings.EqualFold(strings.TrimSpace(publisher), "google") {
				info.OwnedBy = strings.TrimSpace(publisher)
			}
			openAPI := helps.IsVertexOpenAPIModel(name)
			if configured.OpenAPI != nil {
				openAPI = *configured.OpenAPI
			} else if entry.OpenAPI != nil {
				openAPI = *entry.OpenAPI
			}
			if openAPI && info.Thinking == nil {
				info.Thinking = &metadata.ThinkingSupport{Levels: []string{"low", "medium", "high"}}
			}
			break
		}
	}
}

// AppendVertexServiceAccountModels extends the native catalog with credential
// and alias targets. The host supplies creation time and optional reasoning presets.
func AppendVertexServiceAccountModels(baseModels []*ModelInfo, attributes map[string]string, data map[string]any, aliases []config.OAuthModelAlias, created int64, lookup func(string) *metadata.ThinkingSupport) []*ModelInfo {
	seen := make(map[string]struct{}, len(baseModels))
	for _, model := range baseModels {
		if model == nil {
			continue
		}
		if id := strings.ToLower(strings.TrimSpace(model.ID)); id != "" {
			seen[id] = struct{}{}
		}
	}

	var extraNames []string
	addName := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		key := strings.ToLower(trimmed)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		extraNames = append(extraNames, trimmed)
	}

	for _, part := range strings.Split(attributes["openapi_models"], ",") {
		addName(part)
	}
	for _, name := range sdkauth.VertexOpenAPIModelNames(data) {
		addName(name)
	}
	for _, entry := range aliases {
		addName(entry.Name)
	}
	if len(extraNames) == 0 {
		return baseModels
	}

	out := make([]*ModelInfo, 0, len(baseModels)+len(extraNames))
	out = append(out, baseModels...)
	for _, name := range extraNames {
		ownedBy := "google"
		if publisher, _, ok := strings.Cut(helps.NormalizeVertexOpenAPIModel(name), "/"); ok && strings.TrimSpace(publisher) != "" {
			ownedBy = strings.TrimSpace(publisher)
		}
		info := &ModelInfo{
			ID:              name,
			MetadataModelID: name,
			Object:          "model",
			Created:         created,
			OwnedBy:         ownedBy,
			Type:            "vertex",
			DisplayName:     name,
			UserDefined:     true,
			Thinking:        &metadata.ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		}
		if lookup != nil {
			if preset := lookup(name); preset != nil {
				thinking := *preset
				thinking.Levels = slices.Clone(preset.Levels)
				thinking.Modes = slices.Clone(preset.Modes)
				info.Thinking = &thinking
			}
		}
		out = append(out, info)
	}
	return out
}

package pluginhost

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// ModelCatalogSource supplies a read-only snapshot for the normalized provider,
// or all providers when provider is empty. Models may have provider-specific metadata.
type ModelCatalogSource func(ctx context.Context, provider string) ([]registry.AvailableModelCatalogEntry, error)

// SetModelCatalogSource replaces the per-host catalog. A typed nil restores the default.
func (h *Host) SetModelCatalogSource(source ModelCatalogSource) {
	h.modelCatalogSource.Store(source)
}

// callHostModelCatalog serves the read-only host.model.catalog callback.
func (h *Host) callHostModelCatalog(ctx context.Context, request []byte) ([]byte, error) {
	var req pluginapi.HostModelCatalogRequest
	if len(bytesTrimSpace(request)) > 0 {
		if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
			return nil, fmt.Errorf("decode host model catalog request: %w", errUnmarshal)
		}
	}
	out, errHandle := h.handleHostModelCatalog(ctx, req)
	if errHandle != nil {
		return nil, errHandle
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostModelCatalog(ctx context.Context, req pluginapi.HostModelCatalogRequest) (any, error) {
	modelFilter := strings.TrimSpace(req.Model)
	providerFilter := strings.ToLower(strings.TrimSpace(req.Provider))
	source, _ := h.modelCatalogSource.Load().(ModelCatalogSource)
	var catalog []registry.AvailableModelCatalogEntry
	if source != nil {
		var err error
		catalog, err = source(ctx, providerFilter)
		if err != nil {
			return nil, fmt.Errorf("read host model catalog: %w", err)
		}
	} else if reg := registry.GetGlobalRegistry(); reg != nil {
		catalog = reg.GetAvailableModelCatalogByProvider(providerFilter)
	}

	models := make([]pluginapi.HostModelCatalogEntry, 0, len(catalog))
	for _, item := range catalog {
		if item.Info == nil {
			continue
		}
		id := strings.TrimSpace(item.Info.ID)
		if id == "" {
			continue
		}
		if modelFilter != "" && id != modelFilter {
			continue
		}
		providers := item.Providers
		if source != nil && providerFilter != "" {
			if !slices.ContainsFunc(providers, func(p string) bool {
				return strings.EqualFold(strings.TrimSpace(p), providerFilter)
			}) {
				continue
			}
			providers = []string{providerFilter}
		}
		models = append(models, buildHostModelCatalogEntry(item.Info, providers))
	}
	if source != nil {
		slices.SortStableFunc(models, func(a, b pluginapi.HostModelCatalogEntry) int {
			if cmp := strings.Compare(strings.TrimSpace(a.ID), strings.TrimSpace(b.ID)); cmp != 0 {
				return cmp
			}
			return strings.Compare(a.ID, b.ID)
		})
	}
	return pluginapi.HostModelCatalogResponse{Models: models}, nil
}

func buildHostModelCatalogEntry(info *registry.ModelInfo, providers []string) pluginapi.HostModelCatalogEntry {
	if info == nil {
		return pluginapi.HostModelCatalogEntry{}
	}
	object := strings.TrimSpace(info.Object)
	if object == "" {
		object = "model"
	}
	var thinking *pluginapi.HostModelCatalogThinking
	if info.Thinking != nil {
		thinking = &pluginapi.HostModelCatalogThinking{
			Min:            info.Thinking.Min,
			Max:            info.Thinking.Max,
			ZeroAllowed:    info.Thinking.ZeroAllowed,
			DynamicAllowed: info.Thinking.DynamicAllowed,
			DisableType:    info.Thinking.DisableType,
			Levels:         cloneStringSlice(info.Thinking.Levels),
			Modes:          cloneStringSlice(info.Thinking.Modes),
		}
	}
	return pluginapi.HostModelCatalogEntry{
		ID:                         info.ID,
		Object:                     object,
		Created:                    info.Created,
		OwnedBy:                    info.OwnedBy,
		Type:                       info.Type,
		DisplayName:                info.DisplayName,
		Name:                       info.Name,
		Version:                    info.Version,
		Description:                info.Description,
		InputTokenLimit:            int64(info.InputTokenLimit),
		OutputTokenLimit:           int64(info.OutputTokenLimit),
		SupportedGenerationMethods: cloneStringSlice(info.SupportedGenerationMethods),
		ContextLength:              int64(info.ContextLength),
		MaxContextLength:           int64(info.MaxContextLength),
		MaxCompletionTokens:        int64(info.MaxCompletionTokens),
		SupportedParameters:        cloneStringSlice(info.SupportedParameters),
		SupportedInputModalities:   cloneStringSlice(info.SupportedInputModalities),
		SupportedOutputModalities:  cloneStringSlice(info.SupportedOutputModalities),
		SupportsWebSearch:          info.SupportsWebSearch,
		SupportsDecisions:          info.SupportsDecisions,
		Thinking:                   thinking,
		UserDefined:                info.UserDefined,
		Providers:                  cloneStringSlice(providers),
	}
}

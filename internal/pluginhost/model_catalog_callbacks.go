package pluginhost

import (
	"context"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// callHostModelCatalog serves the read-only host.model.catalog callback, returning
// currently published model definitions and display names from the global model registry.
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
	_ = ctx
	reg := registry.GetGlobalRegistry()
	if reg == nil {
		return pluginapi.HostModelCatalogResponse{
			Models: []pluginapi.HostModelCatalogEntry{},
		}, nil
	}

	modelFilter := strings.TrimSpace(req.Model)
	providerFilter := strings.ToLower(strings.TrimSpace(req.Provider))

	var catalog []registry.AvailableModelCatalogEntry
	if providerFilter != "" {
		catalog = reg.GetAvailableModelCatalogByProvider(providerFilter)
	} else {
		catalog = reg.GetAvailableModelCatalog()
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
		models = append(models, buildHostModelCatalogEntry(item.Info, item.Providers))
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

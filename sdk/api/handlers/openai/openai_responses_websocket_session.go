package openai

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func websocketUpstreamSupportsIncrementalInput(attributes map[string]string, metadata map[string]any) bool {
	if len(attributes) > 0 {
		if raw := strings.TrimSpace(attributes["websockets"]); raw != "" {
			parsed, errParse := strconv.ParseBool(raw)
			if errParse == nil {
				return parsed
			}
		}
	}
	if len(metadata) == 0 {
		return false
	}
	raw, ok := metadata["websockets"]
	if !ok || raw == nil {
		return false
	}
	switch value := raw.(type) {
	case bool:
		return value
	case string:
		parsed, errParse := strconv.ParseBool(strings.TrimSpace(value))
		if errParse == nil {
			return parsed
		}
	default:
	}
	return false
}

func (h *OpenAIResponsesAPIHandler) websocketUpstreamSupportsIncrementalInputForModel(modelName string) bool {
	auths, _ := h.responsesWebsocketAvailableAuthsForModel(modelName)
	for _, auth := range auths {
		if responsesWebsocketAuthSupportsIncrementalInput(auth) {
			return true
		}
	}
	return false
}

func (h *OpenAIResponsesAPIHandler) websocketUpstreamSupportsCompactionReplayForModel(modelName string) bool {
	auths, _ := h.responsesWebsocketAvailableAuthsForModel(modelName)
	if len(auths) == 0 {
		return false
	}
	for _, auth := range auths {
		if !responsesWebsocketAuthSupportsCompactionReplay(auth) {
			return false
		}
	}
	return true
}

func (h *OpenAIResponsesAPIHandler) responsesWebsocketAvailableAuthsForModel(modelName string) ([]*coreauth.Auth, string) {
	if h == nil || h.AuthManager == nil {
		return nil, ""
	}
	resolvedModelName := h.responsesWebsocketResolvedModelName(modelName)
	providerSet, modelKey := responsesWebsocketProviderSetForModel(resolvedModelName)
	if len(providerSet) == 0 {
		return nil, modelKey
	}

	now := time.Now()
	auths := h.AuthManager.List()
	available := make([]*coreauth.Auth, 0, len(auths))
	for _, auth := range auths {
		if !h.responsesWebsocketAuthMatchesModel(auth, providerSet, resolvedModelName, modelKey, now) {
			continue
		}
		available = append(available, auth)
	}
	return available, modelKey
}

func (h *OpenAIResponsesAPIHandler) responsesWebsocketHasAlternativeReplayTarget(ctx context.Context, modelName string, rawJSON []byte, failedAuthID string) bool {
	if h == nil || h.BaseAPIHandler == nil || h.AuthManager == nil {
		return false
	}
	return h.HasAlternativeExecutionTarget(ctx, h.HandlerType(), modelName, rawJSON, failedAuthID)
}

func (h *OpenAIResponsesAPIHandler) responsesWebsocketUsesCodexWebsocketPassthrough(modelName string) bool {
	return h.responsesWebsocketUsesUpstreamWebsocketPassthrough(modelName)
}

func (h *OpenAIResponsesAPIHandler) responsesWebsocketUsesUpstreamWebsocketPassthrough(modelName string) bool {
	modelName = strings.TrimSpace(modelName)
	if h == nil || h.AuthManager == nil || modelName == "" {
		return false
	}
	auths, _ := h.responsesWebsocketAvailableAuthsForModel(modelName)
	if len(auths) == 0 {
		return false
	}
	provider := ""
	for _, auth := range auths {
		if auth == nil {
			return false
		}
		authProvider := strings.ToLower(strings.TrimSpace(auth.Provider))
		if authProvider != "codex" && authProvider != "xai" {
			return false
		}
		if provider == "" {
			provider = authProvider
			if _, ok := h.AuthManager.Executor(provider); !ok {
				return false
			}
		} else if authProvider != provider {
			return false
		}
		if !websocketUpstreamSupportsIncrementalInput(auth.Attributes, auth.Metadata) {
			return false
		}
	}
	return provider != ""
}

func responsesWebsocketAuthSupportsIncrementalInput(auth *coreauth.Auth) bool {
	if auth == nil {
		return false
	}
	return websocketUpstreamSupportsIncrementalInput(auth.Attributes, auth.Metadata)
}

func responsesWebsocketBaseModelKey(modelName string) string {
	parsed := thinking.ParseSuffix(modelName)
	if baseModel := strings.TrimSpace(parsed.ModelName); baseModel != "" {
		return baseModel
	}
	return strings.TrimSpace(modelName)
}

func (h *OpenAIResponsesAPIHandler) responsesWebsocketPinnedAuthMatchesModel(auth *coreauth.Auth, modelName string, pinnedModelKey string, homeRuntime bool) bool {
	if auth == nil {
		return false
	}
	now := time.Now()
	if homeRuntime {
		modelKey := responsesWebsocketBaseModelKey(modelName)
		return strings.EqualFold(strings.TrimSpace(pinnedModelKey), strings.TrimSpace(modelKey)) &&
			coreauth.IsAuthAvailableForModel(auth, modelKey, now)
	}
	resolvedModelName := h.responsesWebsocketResolvedModelName(modelName)
	providerSet, modelKey := responsesWebsocketProviderSetForModel(resolvedModelName)
	return h.responsesWebsocketAuthMatchesModel(auth, providerSet, resolvedModelName, modelKey, now)
}

func (h *OpenAIResponsesAPIHandler) responsesWebsocketResolvedModelName(modelName string) string {
	if h != nil && h.BaseAPIHandler != nil {
		return h.ResolveRequestedModelName(modelName)
	}
	var base *handlers.BaseAPIHandler
	return base.ResolveRequestedModelName(modelName)
}

func responsesWebsocketProviderSetForModel(resolvedModelName string) (map[string]struct{}, string) {
	parsed := thinking.ParseSuffix(resolvedModelName)
	baseModel := strings.TrimSpace(parsed.ModelName)
	providers := handlers.RegisteredModelProviders(resolvedModelName, baseModel)
	providerSet := make(map[string]struct{}, len(providers))
	for _, provider := range providers {
		providerKey := strings.TrimSpace(strings.ToLower(provider))
		if providerKey == "" {
			continue
		}
		providerSet[providerKey] = struct{}{}
	}
	exactModel := strings.TrimSpace(resolvedModelName)
	modelKey := baseModel
	if modelKey == "" {
		modelKey = exactModel
	} else if len(providerSet) > 0 && exactModel != baseModel && len(handlers.RegisteredModelProviders(baseModel, baseModel)) == 0 {
		modelKey = exactModel
	}
	return providerSet, modelKey
}

func (h *OpenAIResponsesAPIHandler) responsesWebsocketAuthMatchesModel(auth *coreauth.Auth, providerSet map[string]struct{}, resolvedModelName, modelKey string, now time.Time) bool {
	if auth == nil {
		return false
	}
	providerKey := strings.TrimSpace(strings.ToLower(auth.Provider))
	if _, ok := providerSet[providerKey]; !ok {
		return false
	}
	if (providerKey == "copilot" || providerKey == "devin") && h.AuthManager != nil && !h.AuthManager.HomeEnabled() {
		source := h.AuthManager.ResolveExecutionModel(auth, resolvedModelName)
		return source != "" && h.responsesWebsocketAuthAvailableForModel(auth, resolvedModelName, now)
	}
	exactModel := strings.TrimSpace(resolvedModelName)
	if exactModel != "" && exactModel != modelKey && registry.GetGlobalRegistry().ClientSupportsModel(auth.ID, exactModel) {
		return h.responsesWebsocketAuthAvailableForModel(auth, exactModel, now)
	}
	if modelKey != "" && !registry.GetGlobalRegistry().ClientSupportsModel(auth.ID, modelKey) {
		return false
	}
	return h.responsesWebsocketAuthAvailableForModel(auth, modelKey, now)
}

func responsesWebsocketAuthSupportsCompactionReplay(auth *coreauth.Auth) bool {
	if auth == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(auth.Provider), "codex")
}

func (h *OpenAIResponsesAPIHandler) responsesWebsocketAuthAvailableForModel(auth *coreauth.Auth, modelName string, now time.Time) bool {
	if h != nil && h.BaseAPIHandler != nil && h.AuthManager != nil {
		return h.AuthManager.IsAuthAvailableForModel(auth, modelName, now)
	}
	return coreauth.IsAuthAvailableForModel(auth, modelName, now)
}

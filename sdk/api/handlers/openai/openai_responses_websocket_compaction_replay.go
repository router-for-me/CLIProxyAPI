package openai

import (
	"context"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// websocketCompactionReplayInputSupported evaluates exact capsules against the
// pinned credential or every currently eligible credential on the prepared route.
func (h *OpenAIResponsesAPIHandler) websocketCompactionReplayInputSupported(target handlers.ExecutionPoolTarget, input ojson.Result, pinned *coreauth.Auth) (bool, error) {
	if h == nil || h.AuthManager == nil {
		return false, nil
	}
	supports := func(auth *coreauth.Auth) (bool, error) {
		return h.AuthManager.SupportsResponsesCompactionReplayInput(target.Ctx, auth, input, func(ctx context.Context, auth *coreauth.Auth, item ojson.Result) (bool, error) {
			hooks := target.Options.CompactionHooks
			if hooks == nil || hooks.Expand == nil {
				return false, nil
			}
			model := h.AuthManager.ResolveExecutionModel(auth, target.Model)
			requested, _ := target.Options.Metadata[coreexecutor.RequestedModelMetadataKey].(string)
			response := hooks.Expand(coreexecutor.WithoutWebsocketTransport(ctx), coreexecutor.CompactionExpandHookRequest{
				Provider: strings.TrimSpace(auth.Provider), Model: model, BaseModel: thinking.ParseSuffix(model).ModelName, RequestedModel: requested,
				ItemID: strings.TrimSpace(item.Get("id").String()), EncryptedContent: item.Get("encrypted_content").String(), RawItem: []byte(item.Raw), Metadata: target.Options.Metadata,
			})
			return coreexecutor.ValidateCompactionExpandHookResponse(response)
		})
	}
	if pinned != nil {
		return supports(pinned)
	}
	providers := make(map[string]struct{}, len(target.Providers))
	for _, provider := range target.Providers {
		providers[strings.ToLower(strings.TrimSpace(provider))] = struct{}{}
	}
	modelKey := thinking.ParseSuffix(target.Model).ModelName
	now := time.Now()
	found, allSupported := false, true
	for _, auth := range h.AuthManager.List() {
		if !h.responsesWebsocketAuthMatchesModel(auth, providers, target.Model, modelKey, now) {
			continue
		}
		found = true
		supported, errSupport := supports(auth)
		if errSupport != nil {
			return false, errSupport
		}
		if !supported {
			allSupported = false
		}
	}
	return found && allSupported, nil
}

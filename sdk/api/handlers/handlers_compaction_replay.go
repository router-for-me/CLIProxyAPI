package handlers

import (
	"context"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type preparedCompactionReplayKey struct{}
type preparedCompactionReplay struct {
	owner            *BaseAPIHandler
	model, requestID string
	hooks            *coreexecutor.CompactionHooks
}

// PrepareResponsesCompactionReplay resolves the current route and binds one
// request-owned plugin chain for capability discovery and subsequent execution.
func (h *BaseAPIHandler) PrepareResponsesCompactionReplay(ctx context.Context, handlerType, model string, rawJSON []byte) (ExecutionPoolTarget, bool) {
	target, ok := h.ResolveExecutionPoolTarget(ctx, handlerType, model, rawJSON)
	if !ok {
		return target, false
	}
	requestID := coreauth.ContinuitySessionRequestID(ctx)
	if requestID == "" {
		requestID = uuid.NewString()
	}
	hooks := coreexecutor.MemoizeCompactionHooks(h.compactionHooks(requestID, model, ""))
	state := preparedCompactionReplay{owner: h, model: model, requestID: requestID, hooks: hooks}
	target.Ctx = context.WithValue(target.Ctx, preparedCompactionReplayKey{}, state)
	target.Options.CompactionHooks = hooks
	target.Options.Metadata[coreexecutor.RequestIDMetadataKey] = requestID
	if traceID := logging.GetRequestID(ctx); traceID != "" {
		target.Options.Metadata[coreexecutor.TraceIDMetadataKey] = traceID
	}
	if session := executionSessionIDFromContext(ctx); session != "" {
		target.Options.Metadata[coreexecutor.ExecutionSessionMetadataKey] = session
	}

	return target, true
}

func (h *BaseAPIHandler) executionCompactionHooks(ctx context.Context, requestID, model, skipPluginID string) *coreexecutor.CompactionHooks {
	if ctx != nil && skipPluginID == "" {
		if state, ok := ctx.Value(preparedCompactionReplayKey{}).(preparedCompactionReplay); ok && state.owner == h && state.model == model {
			return state.hooks
		}
	}
	return h.compactionHooks(requestID, model, skipPluginID)
}

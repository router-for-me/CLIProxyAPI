package pluginhost

import (
	"context"
	"fmt"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var bootstrapAfterFunc = context.AfterFunc

func (h *Host) callHostModelExecuteStream(ctx context.Context, request []byte) ([]byte, error) {
	var req rpcHostModelExecutionRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("decode host model execution stream request: %w", errUnmarshal)
	}
	out, err := h.handleHostModelExecuteStream(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostModelExecuteStream(ctx context.Context, req rpcHostModelExecutionRequest) (any, error) {
	if !req.Stream {
		return nil, fmt.Errorf("host.model.execute_stream requires stream=true")
	}
	if errProxy := validateHostModelProxy(req.ProxyURL); errProxy != nil {
		return nil, errProxy
	}
	executor := h.currentModelExecutor()
	if executor == nil {
		return nil, fmt.Errorf("host model executor is unavailable")
	}
	if h == nil || h.modelStreams == nil {
		return nil, fmt.Errorf("host model stream bridge is unavailable")
	}
	callerPluginID := hostCallbackPluginIDFromContext(ctx)
	callerInstance := hostCallbackInstanceFromContext(ctx)
	var callbackPluginID string
	var callbackInstance *hostCallbackInstance
	// One lookup for both the ownership check and the execution context: a
	// second resolve could race with a concurrent open of the same ID.
	var storedCallbackCtx context.Context
	if req.HostCallbackID != "" {
		var exists bool
		if storedCallbackCtx, callbackPluginID, callbackInstance, exists = h.lookupCallbackContext(req.HostCallbackID); exists {
			if callerPluginID != "" && callbackPluginID != "" && callerPluginID != callbackPluginID {
				return nil, fmt.Errorf("host callback ID does not belong to the calling plugin")
			}
			if callerInstance != nil && callbackInstance != nil && callerInstance != callbackInstance {
				return nil, fmt.Errorf("host callback ID does not belong to the calling plugin instance")
			}
		}
	}
	skipPluginID := h.callbackCallerPluginID(ctx, req.HostCallbackID)
	callbackCtx := storedCallbackCtx
	if callbackCtx == nil {
		// Keep the caller's context on a miss; resolving again could pick up a
		// callback scope opened between the two lookups.
		callbackCtx = ctx
	}
	if callbackCtx == nil {
		callbackCtx = context.Background()
	}
	if errCtx := callbackCtx.Err(); errCtx != nil {
		return nil, errCtx
	}
	// Detach request cancellation after handoff while preserving callback values and propagating cancellation during bootstrap.
	streamCtx, cancel := newStreamContext(context.WithoutCancel(callbackCtx))
	inflightID, okBegin := h.modelStreams.begin(callerPluginID, callbackPluginID, callerInstance, callbackInstance, cancel)
	if !okBegin {
		return nil, fmt.Errorf("host plugin callback instance is closed")
	}
	var stopBootstrapCancel func() bool
	if callbackCtx.Done() != nil {
		stopBootstrapCancel = bootstrapAfterFunc(callbackCtx, func() {
			h.modelStreams.abort(inflightID)
		})
		defer func() {
			if stopBootstrapCancel != nil {
				stopBootstrapCancel()
			}
		}()
	}
	if req.HostCallbackID != "" {
		stopInflightScopeCleanup, attachedInflight := h.addCallbackCleanupHandle(req.HostCallbackID, func() {
			h.modelStreams.abort(inflightID)
		})
		if !attachedInflight {
			h.modelStreams.abort(inflightID)
			cancel()
			return nil, fmt.Errorf("host callback context closed while opening model stream")
		}
		defer stopInflightScopeCleanup()
	}
	streamExecCtx := streamCtx
	if hostExecutionInProgress(streamExecCtx) {
		streamExecCtx = withoutDataPlaneUpstreamPath(streamExecCtx)
	}
	streamExecCtx = withHostExecutionInProgress(streamExecCtx)
	stream, errMsg := executor.ExecuteModelStream(streamExecCtx, modelExecutionRequestFromPluginContext(streamExecCtx, req.HostModelExecutionRequest, skipPluginID))
	if errMsg != nil {
		h.modelStreams.abort(inflightID)
		cancel()
		return nil, modelExecutionError(errMsg)
	}
	if stopBootstrapCancel != nil {
		stopped := stopBootstrapCancel()
		stopBootstrapCancel = nil
		if !stopped || callbackCtx.Err() != nil {
			h.modelStreams.abort(inflightID)
			cancel()
			if errCtxStartup := callbackCtx.Err(); errCtxStartup != nil {
				return nil, fmt.Errorf("host model stream closed during startup: %w", errCtxStartup)
			}
			return nil, fmt.Errorf("host model stream closed during startup")
		}
	} else if errCtxStartup := callbackCtx.Err(); errCtxStartup != nil {
		h.modelStreams.abort(inflightID)
		cancel()
		return nil, fmt.Errorf("host model stream closed during startup: %w", errCtxStartup)
	}
	streamID := h.modelStreams.complete(inflightID, callerPluginID, callerInstance, req.HostCallbackID, stream.Chunks, cancel)
	if streamID == "" {
		cancel()
		return nil, fmt.Errorf("host model stream closed during startup")
	}
	if req.HostCallbackID != "" {
		stopScopeCleanup, attached := h.addCallbackCleanupHandle(req.HostCallbackID, func() {
			h.modelStreams.close(callerPluginID, callerInstance, streamID)
		})
		if !attached || !h.modelStreams.setScopeCleanup(callerPluginID, callerInstance, streamID, stopScopeCleanup) {
			h.modelStreams.close(callerPluginID, callerInstance, streamID)
			return nil, fmt.Errorf("host callback context closed while opening model stream")
		}
	}
	return pluginapi.HostModelStreamResponse{
		StatusCode: stream.StatusCode,
		Headers:    cloneHeader(stream.Headers),
		StreamID:   streamID,
	}, nil
}

func (h *Host) callHostModelStreamRead(ctx context.Context, request []byte) ([]byte, error) {
	var req pluginapi.HostModelStreamReadRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("decode host model stream read request: %w", errUnmarshal)
	}
	out, err := h.handleHostModelStreamRead(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostModelStreamRead(ctx context.Context, req pluginapi.HostModelStreamReadRequest) (any, error) {
	if h == nil || h.modelStreams == nil {
		return nil, fmt.Errorf("host model stream bridge is unavailable")
	}
	chunk, done, errRead := h.modelStreams.read(ctx, hostCallbackPluginIDFromContext(ctx), hostCallbackInstanceFromContext(ctx), req.StreamID)
	if errRead != nil {
		return nil, errRead
	}
	resp := pluginapi.HostModelStreamReadResponse{
		Payload: chunk.Payload,
		Done:    done,
	}
	if chunk.Err != nil {
		resp.Error = chunk.Err.Error()
		resp.Done = true
	}
	return resp, nil
}

func (h *Host) callHostModelStreamClose(ctx context.Context, request []byte) ([]byte, error) {
	var req pluginapi.HostModelStreamCloseRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("decode host model stream close request: %w", errUnmarshal)
	}
	out, err := h.handleHostModelStreamClose(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostModelStreamClose(ctx context.Context, req pluginapi.HostModelStreamCloseRequest) (any, error) {
	if h != nil && h.modelStreams != nil {
		h.modelStreams.close(hostCallbackPluginIDFromContext(ctx), hostCallbackInstanceFromContext(ctx), req.StreamID)
	}
	return rpcEmptyResponse{}, nil
}

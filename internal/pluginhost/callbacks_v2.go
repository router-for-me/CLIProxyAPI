package pluginhost

import (
	"context"
	"errors"
	"fmt"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func (h *Host) fromV2(ctx context.Context, f *wire.Frame) (*wire.Frame, error) {
	if f == nil || f.Key.Direction != wire.Host || f.Kind != wire.Request || !f.Key.Valid() {
		return nil, wire.ErrInvalid
	}
	if instance := hostCallbackInstanceFromContext(ctx); instance != nil && instance.closed.Load() {
		return nil, fmt.Errorf("host plugin callback instance is closed")
	}
	msg, err := f.Message()
	if err != nil {
		return nil, err
	}
	req := binaryMethods[f.Key].request()
	if err = wire.DecodeRecord(f, msg, req, binaryFields, f.Key.ID == 11); err != nil {
		return nil, err
	}
	var streamID string
	switch r := req.(type) {
	case *rpcStreamEmitRequest:
		streamID = r.StreamID
	case *rpcStreamCloseRequest:
		streamID = r.StreamID
	}
	if f.Key.ID == 11 || f.Key.ID == 12 {
		if err = h.streams.awaitV2(ctx, streamID, msg.GetWaitForActivation() && !f.Synchronous); err != nil {
			if errors.Is(err, errStreamNotReady) {
				return nil, pluginabi.NewError("stream_not_ready", err.Error())
			}
			if errors.Is(err, errStreamBridgeClosed) {
				return nil, pluginabi.NewError("stream_closed", err.Error())
			}
			return nil, err
		}
	}
	out, err := h.dispatchCallback(ctx, f.Key, req)
	if err != nil {
		var detail *pluginabi.Error
		if errors.As(err, &detail) {
			return nil, detail
		}
		return nil, pluginabi.NewError("host_call_failed", err.Error(), clienterror.HTTPStatusFromError(err))
	}
	if f.Key.Void() {
		return nil, nil
	}
	return encodeV2(f.Key, wire.Success, out)
}
func (h *Host) dispatchCallback(ctx context.Context, key wire.Key, req any) (any, error) {
	switch key.ID {
	case 1:
		return h.handleHostHTTPDo(ctx, *req.(*rpcHostHTTPRequest))
	case 2:
		return h.handleHostHTTPDoStream(ctx, *req.(*rpcHostHTTPRequest))
	case 3:
		return h.handleHostHTTPOperationOpen(ctx, *req.(*rpcHostHTTPOperationOpenRequest))
	case 4:
		return h.handleHostHTTPCancel(ctx, *req.(*rpcHostHTTPCancelRequest))
	case 5:
		return h.handleHostHTTPStreamRead(ctx, *req.(*rpcHostHTTPStreamReadRequest))
	case 6:
		return h.handleHostHTTPStreamClose(ctx, *req.(*rpcHostHTTPStreamCloseRequest))
	case 7:
		return h.handleHostModelExecute(ctx, *req.(*rpcHostModelExecutionRequest))
	case 8:
		return h.handleHostModelExecuteStream(ctx, *req.(*rpcHostModelExecutionRequest))
	case 9:
		return h.handleHostModelStreamRead(ctx, *req.(*pluginapi.HostModelStreamReadRequest))
	case 10:
		return h.handleHostModelStreamClose(ctx, *req.(*pluginapi.HostModelStreamCloseRequest))
	case 11:
		return h.handleHostStreamEmit(ctx, *req.(*rpcStreamEmitRequest))
	case 12:
		return h.handleHostStreamClose(ctx, *req.(*rpcStreamCloseRequest))
	case 13:
		return h.handleHostLog(ctx, *req.(*rpcHostLogRequest))
	case 14:
		return h.handleHostAuthList(ctx, *req.(*rpcEmptyResponse))
	case 15:
		return h.handleHostAuthGet(ctx, *req.(*rpcHostAuthGetRequest))
	case 16:
		return h.handleHostAuthGetRuntime(ctx, *req.(*rpcHostAuthGetRequest))
	case 17:
		return h.handleHostAuthSave(ctx, *req.(*pluginapi.HostAuthSaveRequest))
	case 18:
		return h.handleHostAuthModels(ctx, *req.(*pluginapi.HostAuthModelsRequest))
	case 19:
		return h.handleHostAffinityLookup(ctx, *req.(*pluginapi.HostAffinityLookupRequest))
	case 20:
		return h.handleHostContextDone(ctx, *req.(*pluginapi.HostContextDoneRequest))
	case 21:
		return h.handleHostContextWait(ctx, *req.(*pluginapi.HostContextWaitRequest))
	case 22:
		return h.handleHostRoutingResetCooldown(ctx, *req.(*pluginapi.HostRoutingResetCooldownRequest))
	case 23:
		return h.handleHostModelCatalog(ctx, *req.(*pluginapi.HostModelCatalogRequest))
	}
	return nil, wire.ErrInvalid
}

package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

type rpcHostHTTPRequest struct {
	HTTPClientID   string                     `json:"http_client_id,omitempty"`
	HostCallbackID string                     `json:"host_callback_id,omitempty"`
	OperationID    string                     `json:"operation_id,omitempty"`
	Method         string                     `json:"method,omitempty"`
	URL            string                     `json:"url,omitempty"`
	Headers        httpHeader                 `json:"headers,omitempty"`
	Body           []byte                     `json:"body,omitempty"`
	WireProfile    *pluginapi.HTTPWireProfile `json:"wire_profile,omitempty"`
	Request        *httpRequest               `json:"request,omitempty"`
}

type httpHeader map[string][]string

type httpRequest struct {
	Method      string                     `json:"method,omitempty"`
	URL         string                     `json:"url,omitempty"`
	Headers     httpHeader                 `json:"headers,omitempty"`
	Body        []byte                     `json:"body,omitempty"`
	WireProfile *pluginapi.HTTPWireProfile `json:"wire_profile,omitempty"`
}

type rpcHostHTTPStreamResponse struct {
	StatusCode int                         `json:"status_code"`
	Headers    httpHeader                  `json:"headers,omitempty"`
	StreamID   string                      `json:"stream_id,omitempty"`
	Chunks     []pluginapi.HTTPStreamChunk `json:"chunks,omitempty"`
}

type rpcHostHTTPStreamReadRequest struct {
	StreamID string `json:"stream_id"`
}

type rpcHostHTTPStreamReadResponse struct {
	Payload []byte `json:"payload,omitempty"`
	Error   string `json:"error,omitempty"`
	Done    bool   `json:"done,omitempty"`
}

type rpcHostHTTPStreamCloseRequest struct {
	StreamID string `json:"stream_id"`
}

type rpcHostHTTPOperationOpenRequest struct {
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcHostHTTPOperationOpenResponse struct {
	OperationID string `json:"operation_id"`
}

type rpcHostHTTPCancelRequest struct {
	HostCallbackID string `json:"host_callback_id,omitempty"`
	OperationID    string `json:"operation_id"`
}

type rpcHostLogRequest struct {
	HostCallbackID string         `json:"host_callback_id,omitempty"`
	Level          string         `json:"level,omitempty"`
	Message        string         `json:"message,omitempty"`
	Fields         map[string]any `json:"fields,omitempty"`
}

type rpcHostModelExecutionRequest struct {
	pluginapi.HostModelExecutionRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type dynamicHostCallbackEntry struct {
	host     *Host
	pluginID string
	instance *hostCallbackInstance
}

type hostCallbackPluginIDKey struct{}
type hostCallbackInstanceKey struct{}

type hostCallbackInstance struct {
	closed atomic.Bool
}

func withHostCallbackPluginID(ctx context.Context, pluginID string) context.Context {
	pluginID = strings.TrimSpace(pluginID)
	if pluginID == "" {
		if ctx == nil {
			return context.Background()
		}
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, hostCallbackPluginIDKey{}, pluginID)
}

func withHostCallbackIdentity(ctx context.Context, pluginID string, instance *hostCallbackInstance) context.Context {
	ctx = withHostCallbackPluginID(ctx, pluginID)
	if ctx == nil {
		ctx = context.Background()
	}
	if instance != nil {
		ctx = context.WithValue(ctx, hostCallbackInstanceKey{}, instance)
	}
	return ctx
}

func hostCallbackInstanceFromContext(ctx context.Context) *hostCallbackInstance {
	if ctx == nil {
		return nil
	}
	instance, _ := ctx.Value(hostCallbackInstanceKey{}).(*hostCallbackInstance)
	return instance
}

func hostCallbackPluginIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	pluginID, _ := ctx.Value(hostCallbackPluginIDKey{}).(string)
	return strings.TrimSpace(pluginID)
}

func (h *Host) callFromPlugin(ctx context.Context, method string, request []byte) ([]byte, error) {
	if instance := hostCallbackInstanceFromContext(ctx); instance != nil && instance.closed.Load() {
		return nil, fmt.Errorf("host plugin callback instance is closed")
	}
	switch method {
	case pluginabi.MethodHostModelExecute:
		return h.callHostModelExecute(ctx, request)
	case pluginabi.MethodHostModelExecuteStream:
		return h.callHostModelExecuteStream(ctx, request)
	case pluginabi.MethodHostModelStreamRead:
		return h.callHostModelStreamRead(ctx, request)
	case pluginabi.MethodHostModelStreamClose:
		return h.callHostModelStreamClose(ctx, request)
	case pluginabi.MethodHostModelCatalog:
		return h.callHostModelCatalog(ctx, request)
	case pluginabi.MethodHostHTTPDo:
		return h.callHostHTTPDo(ctx, request)
	case pluginabi.MethodHostHTTPDoStream:
		return h.callHostHTTPDoStream(ctx, request)
	case pluginabi.MethodHostHTTPOperationOpen:
		return h.callHostHTTPOperationOpen(ctx, request)
	case pluginabi.MethodHostHTTPCancel:
		return h.callHostHTTPCancel(ctx, request)
	case pluginabi.MethodHostHTTPStreamRead:
		return h.callHostHTTPStreamRead(ctx, request)
	case pluginabi.MethodHostHTTPStreamClose:
		return h.callHostHTTPStreamClose(ctx, request)
	case pluginabi.MethodHostStreamEmit:
		return h.callHostStreamEmit(ctx, request)
	case pluginabi.MethodHostStreamClose:
		return h.callHostStreamClose(ctx, request)
	case pluginabi.MethodHostLog:
		return h.callHostLog(ctx, request)
	case pluginabi.MethodHostAuthList:
		return h.callHostAuthList(ctx, request)
	case pluginabi.MethodHostAuthGet:
		return h.callHostAuthGet(ctx, request)
	case pluginabi.MethodHostAuthGetRuntime:
		return h.callHostAuthGetRuntime(ctx, request)
	case pluginabi.MethodHostAuthSave:
		return h.callHostAuthSave(ctx, request)
	case pluginabi.MethodHostAuthModels:
		return h.callHostAuthModels(ctx, request)
	case pluginabi.MethodHostAffinityLookup:
		return h.callHostAffinityLookup(ctx, request)
	case pluginabi.MethodHostContextDone:
		return h.callHostContextDone(ctx, request)
	case pluginabi.MethodHostContextWait:
		return h.callHostContextWait(ctx, request)
	case pluginabi.MethodHostRoutingResetCooldown:
		return h.callHostRoutingResetCooldown(ctx, request)
	default:
		return nil, fmt.Errorf("unsupported host callback %s", method)
	}
}

func (h *Host) callbackCallerPluginID(ctx context.Context, callbackID string) string {
	if pluginID := hostCallbackPluginIDFromContext(ctx); pluginID != "" {
		return pluginID
	}
	return h.callbackContextPluginID(callbackID)
}

func (h *Host) callHostHTTPDo(ctx context.Context, request []byte) ([]byte, error) {
	var req rpcHostHTTPRequest
	if err := json.Unmarshal(request, &req); err != nil {
		return nil, fmt.Errorf("decode host http request: %w", err)
	}
	out, err := h.handleHostHTTPDo(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostHTTPDo(ctx context.Context, req rpcHostHTTPRequest) (any, error) {
	httpReq, callbackID, operationID, errDecode := hostHTTPRequest(req)
	if errDecode != nil {
		return nil, errDecode
	}
	operation, errAcquire := h.acquireHostHTTPOperation(ctx, callbackID, operationID)
	if errAcquire != nil {
		return nil, errAcquire
	}
	defer operation.finish()
	resp, errDo := h.newHTTPClientWithProxy(nil, oauthProxyURLFromContext(operation.ctx)).Do(operation.ctx, httpReq)
	if errDo != nil {
		return nil, errDo
	}
	return resp, nil
}

func newStreamContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(ctx)
}

func (h *Host) callHostHTTPDoStream(ctx context.Context, request []byte) ([]byte, error) {
	var req rpcHostHTTPRequest
	if err := json.Unmarshal(request, &req); err != nil {
		return nil, fmt.Errorf("decode host http request: %w", err)
	}
	out, err := h.handleHostHTTPDoStream(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostHTTPDoStream(ctx context.Context, req rpcHostHTTPRequest) (any, error) {
	httpReq, callbackID, operationID, errDecode := hostHTTPRequest(req)
	if errDecode != nil {
		return nil, errDecode
	}
	operation, errAcquire := h.acquireHostHTTPOperation(ctx, callbackID, operationID)
	if errAcquire != nil {
		return nil, errAcquire
	}
	streamCtx := operation.ctx
	streamID := ""
	keepStream := false
	defer func() {
		if keepStream {
			return
		}
		if streamID != "" && h != nil && h.httpStreams != nil {
			h.httpStreams.close(operation.pluginID, operation.instance, streamID)
		}
		operation.finish()
	}()

	resp, errDo := h.newHTTPClientWithProxy(nil, oauthProxyURLFromContext(streamCtx)).DoStream(streamCtx, httpReq)
	if errDo != nil {
		return nil, errDo
	}
	if h != nil && h.httpStreams != nil {
		streamID = h.httpStreams.open(operation.pluginID, operation.instance, resp.Chunks, operation.cancel, operation.finish)
	}
	if streamID == "" {
		return nil, fmt.Errorf("host http stream bridge is unavailable")
	}
	rawResp := rpcHostHTTPStreamResponse{
		StatusCode: resp.StatusCode,
		Headers:    httpHeader(resp.Headers),
		StreamID:   streamID,
	}
	if operation.entry != nil {
		cleanupStream := func() {
			h.httpStreams.close(operation.pluginID, operation.instance, streamID)
		}
		if !h.httpOperations.setCleanup(operation.pluginID, operation.operationID, operation.entry, cleanupStream) {
			return nil, context.Canceled
		}
	}
	keepStream = true
	return rawResp, nil
}

func (h *Host) callHostHTTPOperationOpen(ctx context.Context, request []byte) ([]byte, error) {
	var req rpcHostHTTPOperationOpenRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("decode host http operation open request: %w", errUnmarshal)
	}
	out, err := h.handleHostHTTPOperationOpen(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostHTTPOperationOpen(ctx context.Context, req rpcHostHTTPOperationOpenRequest) (any, error) {
	operationID, errOpen := h.openHostHTTPOperation(ctx, req.HostCallbackID)
	if errOpen != nil {
		return nil, errOpen
	}
	return rpcHostHTTPOperationOpenResponse{OperationID: operationID}, nil
}

func (h *Host) callHostHTTPCancel(ctx context.Context, request []byte) ([]byte, error) {
	var req rpcHostHTTPCancelRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("decode host http cancel request: %w", errUnmarshal)
	}
	out, err := h.handleHostHTTPCancel(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostHTTPCancel(ctx context.Context, req rpcHostHTTPCancelRequest) (any, error) {
	operationID := strings.TrimSpace(req.OperationID)
	if operationID == "" {
		return nil, fmt.Errorf("host http operation id is required")
	}
	if h != nil && h.httpOperations != nil {
		pluginID := h.callbackCallerPluginID(ctx, req.HostCallbackID)
		instance := hostCallbackInstanceFromContext(ctx)
		if instance == nil {
			_, _, instance, _ = h.lookupCallbackContext(req.HostCallbackID)
		}
		h.httpOperations.cancel(pluginID, instance, operationID)
	}
	return rpcEmptyResponse{}, nil
}

func (h *Host) callHostHTTPStreamRead(ctx context.Context, request []byte) ([]byte, error) {
	var req rpcHostHTTPStreamReadRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("decode host http stream read request: %w", errUnmarshal)
	}
	out, err := h.handleHostHTTPStreamRead(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostHTTPStreamRead(ctx context.Context, req rpcHostHTTPStreamReadRequest) (any, error) {
	if h == nil || h.httpStreams == nil {
		return nil, fmt.Errorf("host http stream bridge is unavailable")
	}
	chunk, done, errRead := h.httpStreams.read(ctx, hostCallbackPluginIDFromContext(ctx), hostCallbackInstanceFromContext(ctx), req.StreamID)
	if errRead != nil {
		return nil, errRead
	}
	resp := rpcHostHTTPStreamReadResponse{
		Payload: chunk.Payload,
		Done:    done,
	}
	if chunk.Err != nil {
		resp.Error = chunk.Err.Error()
		resp.Done = true
	}
	return resp, nil
}

func (h *Host) callHostHTTPStreamClose(ctx context.Context, request []byte) ([]byte, error) {
	var req rpcHostHTTPStreamCloseRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("decode host http stream close request: %w", errUnmarshal)
	}
	out, err := h.handleHostHTTPStreamClose(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostHTTPStreamClose(ctx context.Context, req rpcHostHTTPStreamCloseRequest) (any, error) {
	if h != nil && h.httpStreams != nil {
		h.httpStreams.close(hostCallbackPluginIDFromContext(ctx), hostCallbackInstanceFromContext(ctx), req.StreamID)
	}
	return rpcEmptyResponse{}, nil
}

func decodeHostHTTPRequest(raw []byte) (pluginapi.HTTPRequest, error) {
	httpReq, _, errDecode := decodeHostHTTPRequestWithCallbackID(raw)
	return httpReq, errDecode
}

func decodeHostHTTPRequestWithCallbackID(raw []byte) (pluginapi.HTTPRequest, string, error) {
	httpReq, callbackID, _, errDecode := decodeHostHTTPRequestWithOperationID(raw)
	return httpReq, callbackID, errDecode
}

func decodeHostHTTPRequestWithOperationID(raw []byte) (pluginapi.HTTPRequest, string, string, error) {
	var req rpcHostHTTPRequest
	if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
		return pluginapi.HTTPRequest{}, "", "", fmt.Errorf("decode host http request: %w", errUnmarshal)
	}
	return hostHTTPRequest(req)
}
func hostHTTPRequest(req rpcHostHTTPRequest) (pluginapi.HTTPRequest, string, string, error) {
	if req.Request != nil {
		wireProfile := req.Request.WireProfile
		if wireProfile == nil {
			wireProfile = req.WireProfile
		}
		return pluginapi.HTTPRequest{
			Method:      req.Request.Method,
			URL:         req.Request.URL,
			Headers:     map[string][]string(req.Request.Headers),
			Body:        req.Request.Body,
			WireProfile: cloneWireProfile(wireProfile),
		}, req.HostCallbackID, strings.TrimSpace(req.OperationID), nil
	}
	return pluginapi.HTTPRequest{
		Method:      req.Method,
		URL:         req.URL,
		Headers:     map[string][]string(req.Headers),
		Body:        req.Body,
		WireProfile: cloneWireProfile(req.WireProfile),
	}, req.HostCallbackID, strings.TrimSpace(req.OperationID), nil
}

func cloneWireProfile(src *pluginapi.HTTPWireProfile) *pluginapi.HTTPWireProfile {
	if src == nil {
		return nil
	}
	dst := *src
	dst.HeaderProfile = append([]string(nil), src.HeaderProfile...)
	return &dst
}

func (h *Host) callHostStreamEmit(ctx context.Context, request []byte) ([]byte, error) {
	var req rpcStreamEmitRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("decode stream emit request: %w", errUnmarshal)
	}
	out, err := h.handleHostStreamEmit(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostStreamEmit(ctx context.Context, req rpcStreamEmitRequest) (any, error) {
	chunk := pluginapi.ExecutorStreamChunk{
		Payload:           req.Payload,
		UsageMeasurements: clonePluginUsageMeasurements(req.UsageMeasurements),
	}
	chunk.Err = rpcStreamError(req.Error, req.ErrorDetail)
	if errEmit := h.streams.emitForCaller(ctx, hostCallbackPluginIDFromContext(ctx), hostCallbackInstanceFromContext(ctx), req.StreamID, chunk); errEmit != nil {
		return nil, errEmit
	}
	return rpcEmptyResponse{}, nil
}

func (h *Host) callHostStreamClose(ctx context.Context, request []byte) ([]byte, error) {
	var req rpcStreamCloseRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("decode stream close request: %w", errUnmarshal)
	}
	out, err := h.handleHostStreamClose(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostStreamClose(ctx context.Context, req rpcStreamCloseRequest) (any, error) {
	if errClose := h.streams.closeForCaller(hostCallbackPluginIDFromContext(ctx), hostCallbackInstanceFromContext(ctx), req.StreamID, rpcStreamError(req.Error, req.ErrorDetail), req.UsageMeasurements); errClose != nil {
		return nil, errClose
	}
	return rpcEmptyResponse{}, nil
}

func (h *Host) callHostModelExecute(ctx context.Context, request []byte) ([]byte, error) {
	var req rpcHostModelExecutionRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("decode host model execution request: %w", errUnmarshal)
	}
	out, err := h.handleHostModelExecute(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostModelExecute(ctx context.Context, req rpcHostModelExecutionRequest) (any, error) {
	if req.Stream {
		return nil, fmt.Errorf("host.model.execute requires stream=false")
	}
	if errProxy := validateHostModelProxy(req.ProxyURL); errProxy != nil {
		return nil, errProxy
	}
	executor := h.currentModelExecutor()
	if executor == nil {
		return nil, fmt.Errorf("host model executor is unavailable")
	}
	// A callback ID names a request scope owned by one plugin instance. Refuse
	// another plugins ID so a caller cannot borrow that requests context (and
	// with it the data-plane upstream path declared for that route).
	// One lookup, used both for the ownership check and as the execution
	// context: re-resolving after the check would race with a concurrent open of
	// the same callback ID.
	var callbackCtx context.Context
	if req.HostCallbackID != "" {
		if stored, callbackPluginID, callbackInstance, exists := h.lookupCallbackContext(req.HostCallbackID); exists {
			callerPluginID := hostCallbackPluginIDFromContext(ctx)
			callerInstance := hostCallbackInstanceFromContext(ctx)
			if callerPluginID != "" && callbackPluginID != "" && callerPluginID != callbackPluginID {
				return nil, fmt.Errorf("host callback ID does not belong to the calling plugin")
			}
			if callerInstance != nil && callbackInstance != nil && callerInstance != callbackInstance {
				return nil, fmt.Errorf("host callback ID does not belong to the calling plugin instance")
			}
			callbackCtx = stored
		}
	}
	skipPluginID := h.callbackCallerPluginID(ctx, req.HostCallbackID)
	if callbackCtx != nil {
		ctx = callbackCtx
	}
	// On a miss keep the caller's context: resolving again could pick up a
	// callback scope opened between the two lookups and hand it to this caller.
	// Only the data-plane execution that declared the target may use it; a
	// nested call made by an interceptor or router plugin during that execution
	// is a different request and must not inherit the declared endpoint.
	execCtx := ctx
	if hostExecutionInProgress(execCtx) {
		execCtx = withoutDataPlaneUpstreamPath(execCtx)
	}
	execCtx = withHostExecutionInProgress(execCtx)
	resp, errMsg := executor.ExecuteModel(execCtx, modelExecutionRequestFromPluginContext(execCtx, req.HostModelExecutionRequest, skipPluginID))
	if errMsg != nil {
		return nil, modelExecutionError(errMsg)
	}
	return pluginapi.HostModelExecutionResponse{
		StatusCode: resp.StatusCode,
		Headers:    cloneHeader(resp.Headers),
		Body:       resp.Body,
	}, nil
}

func modelExecutionRequestFromPlugin(req pluginapi.HostModelExecutionRequest, skipPluginID string) handlers.ModelExecutionRequest {
	return handlers.ModelExecutionRequest{
		EntryProtocol:           req.EntryProtocol,
		ExitProtocol:            req.ExitProtocol,
		Model:                   req.Model,
		Stream:                  req.Stream,
		Body:                    req.Body,
		Headers:                 canonicalHeader(req.Headers),
		Query:                   cloneValues(req.Query),
		Alt:                     req.Alt,
		SkipInterceptorPluginID: skipPluginID,
		SkipRouterPluginID:      skipPluginID,
		ForcedProvider:          req.ForcedProvider,
		AuthID:                  req.AuthID,
		ProxyURL:                strings.TrimSpace(req.ProxyURL),
		Path:                    strings.TrimSpace(req.Path),
		CallerScope:             strings.TrimSpace(req.CallerScope),
	}
}

// modelExecutionRequestFromPluginContext converts a plugin model execution
// request and, when ctx belongs to a plugin data-plane request, attaches the
// upstream path declared for the matched route. The declared route value is
// authoritative: a per-call Path from the plugin cannot override it, so a
// plugin can only forward to the target it registered. Path is still carried
// for request-path consumers such as image endpoint detection.
func modelExecutionRequestFromPluginContext(ctx context.Context, req pluginapi.HostModelExecutionRequest, skipPluginID string) handlers.ModelExecutionRequest {
	out := modelExecutionRequestFromPlugin(req, skipPluginID)
	if routeUpstream := dataPlaneUpstreamPathFromContext(ctx); routeUpstream != "" {
		out.UpstreamPath = routeUpstream
	}
	return out
}

func validateHostModelProxy(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if !proxyutil.ValidRequestProxy(raw) {
		return &modelExecutionStatusError{
			err:        fmt.Errorf("invalid proxy_url"),
			statusCode: http.StatusBadRequest,
		}
	}
	return nil
}

type modelExecutionStatusError struct {
	err        error
	statusCode int
}

func (e *modelExecutionStatusError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	if e.statusCode > 0 {
		return fmt.Sprintf("model execution failed with status %d", e.statusCode)
	}
	return "model execution failed"
}

func (e *modelExecutionStatusError) StatusCode() int {
	return e.statusCode
}

func (e *modelExecutionStatusError) Unwrap() error {
	return e.err
}

func modelExecutionError(errMsg *interfaces.ErrorMessage) error {
	if errMsg == nil {
		return nil
	}
	if errMsg.StatusCode > 0 && clienterror.HTTPStatusFromError(errMsg.Error) != errMsg.StatusCode {
		return &modelExecutionStatusError{
			err:        errMsg.Error,
			statusCode: errMsg.StatusCode,
		}
	}
	if errMsg.Error != nil {
		return errMsg.Error
	}
	return fmt.Errorf("model execution failed")
}

func (h *Host) callHostLog(ctx context.Context, request []byte) ([]byte, error) {
	var req rpcHostLogRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("decode host log request: %w", errUnmarshal)
	}
	out, err := h.handleHostLog(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostLog(ctx context.Context, req rpcHostLogRequest) (any, error) {
	ctx = h.resolveCallbackContext(req.HostCallbackID, ctx)
	message := strings.TrimSpace(req.Message)
	if message == "" {
		message = "plugin log"
	}
	fields := log.Fields{}
	for key, value := range req.Fields {
		key = strings.TrimSpace(key)
		if key != "" {
			fields[key] = value
		}
	}
	if requestID := logging.GetRequestID(ctx); requestID != "" {
		fields["request_id"] = requestID
	}
	entry := log.WithFields(fields)
	switch strings.ToLower(strings.TrimSpace(req.Level)) {
	case "trace":
		entry.Trace(message)
	case "info":
		entry.Info(message)
	case "warn", "warning":
		entry.Warn(message)
	case "error":
		entry.Error(message)
	default:
		entry.Debug(message)
	}
	return rpcEmptyResponse{}, nil
}

func contextDoneReason(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	default:
		return "done"
	}
}

func (h *Host) resolveOwnedCallbackContext(ctx context.Context, callbackID string) (context.Context, <-chan struct{}, bool, error) {
	callbackID = strings.TrimSpace(callbackID)
	if callbackID == "" {
		return nil, nil, false, fmt.Errorf("host_callback_id is required")
	}
	targetCtx, callbackPluginID, callbackInstance, closedCh, exists := h.lookupCallbackContextWithClosed(callbackID)
	if !exists {
		return nil, nil, false, nil
	}
	callerPluginID := hostCallbackPluginIDFromContext(ctx)
	if callerPluginID != "" && callbackPluginID != callerPluginID {
		return nil, nil, false, fmt.Errorf("host callback ID does not belong to the calling plugin")
	}
	callerInstance := hostCallbackInstanceFromContext(ctx)
	if callerInstance != callbackInstance && (callerInstance != nil || callbackInstance != nil) {
		return nil, nil, false, fmt.Errorf("host callback ID does not belong to the calling plugin instance")
	}
	return targetCtx, closedCh, true, nil
}

func (h *Host) callHostContextDone(ctx context.Context, request []byte) ([]byte, error) {
	var req pluginapi.HostContextDoneRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("decode host context done request: %w", errUnmarshal)
	}
	out, err := h.handleHostContextDone(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostContextDone(ctx context.Context, req pluginapi.HostContextDoneRequest) (any, error) {
	targetCtx, _, exists, errResolve := h.resolveOwnedCallbackContext(ctx, req.HostCallbackID)
	if errResolve != nil {
		return nil, errResolve
	}
	if !exists {
		return pluginapi.HostContextDoneResponse{
			Done:   true,
			Reason: "closed",
			Error:  "host callback context is closed",
		}, nil
	}
	if errCtx := targetCtx.Err(); errCtx != nil {
		return pluginapi.HostContextDoneResponse{
			Done:   true,
			Reason: contextDoneReason(errCtx),
			Error:  errCtx.Error(),
		}, nil
	}
	return pluginapi.HostContextDoneResponse{Done: false}, nil
}

func (h *Host) callHostContextWait(ctx context.Context, request []byte) ([]byte, error) {
	var req pluginapi.HostContextWaitRequest
	if errUnmarshal := json.Unmarshal(request, &req); errUnmarshal != nil {
		return nil, fmt.Errorf("decode host context wait request: %w", errUnmarshal)
	}
	out, err := h.handleHostContextWait(ctx, req)
	if err != nil {
		return nil, err
	}
	return marshalRPCResult(out)
}

func (h *Host) handleHostContextWait(ctx context.Context, req pluginapi.HostContextWaitRequest) (any, error) {
	if req.TimeoutMS < 0 {
		return nil, fmt.Errorf("timeout_ms must be non-negative")
	}
	targetCtx, closedCh, exists, errResolve := h.resolveOwnedCallbackContext(ctx, req.HostCallbackID)
	if errResolve != nil {
		return nil, errResolve
	}
	if !exists {
		return pluginapi.HostContextWaitResponse{
			Done:   true,
			Reason: "closed",
			Error:  "host callback context is closed",
		}, nil
	}
	if errCtx := targetCtx.Err(); errCtx != nil {
		return pluginapi.HostContextWaitResponse{
			Done:   true,
			Reason: contextDoneReason(errCtx),
			Error:  errCtx.Error(),
		}, nil
	}

	var callerDone <-chan struct{}
	if ctx != nil {
		callerDone = ctx.Done()
	}
	var timer *time.Timer
	var timerCh <-chan time.Time
	if req.TimeoutMS > 0 {
		maxTimeoutMS := int64(math.MaxInt64 / int64(time.Millisecond))
		timeoutMS := req.TimeoutMS
		if timeoutMS > maxTimeoutMS {
			timeoutMS = maxTimeoutMS
		}
		timer = time.NewTimer(time.Duration(timeoutMS) * time.Millisecond)
		defer timer.Stop()
		timerCh = timer.C
	}

	select {
	case <-targetCtx.Done():
		errCtx := targetCtx.Err()
		return pluginapi.HostContextWaitResponse{
			Done:   true,
			Reason: contextDoneReason(errCtx),
			Error:  errCtx.Error(),
		}, nil
	case <-closedCh:
		if errCtx := targetCtx.Err(); errCtx != nil {
			return pluginapi.HostContextWaitResponse{
				Done:   true,
				Reason: contextDoneReason(errCtx),
				Error:  errCtx.Error(),
			}, nil
		}
		return pluginapi.HostContextWaitResponse{
			Done:   true,
			Reason: "closed",
			Error:  "host callback context is closed",
		}, nil
	case <-callerDone:
		if errCtx := targetCtx.Err(); errCtx != nil {
			return pluginapi.HostContextWaitResponse{
				Done:   true,
				Reason: contextDoneReason(errCtx),
				Error:  errCtx.Error(),
			}, nil
		}
		errCaller := ctx.Err()
		return pluginapi.HostContextWaitResponse{
			Done:   true,
			Reason: contextDoneReason(errCaller),
			Error:  errCaller.Error(),
		}, nil
	case <-timerCh:
		if errCtx := targetCtx.Err(); errCtx != nil {
			return pluginapi.HostContextWaitResponse{
				Done:   true,
				Reason: contextDoneReason(errCtx),
				Error:  errCtx.Error(),
			}, nil
		}
		return pluginapi.HostContextWaitResponse{
			Done:     false,
			TimedOut: true,
		}, nil
	}
}

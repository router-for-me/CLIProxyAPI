package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

const schedulerPickCancelTimeout = 5 * time.Second

type rpcPluginAdapter struct {
	id                  string
	host                *Host
	client              pluginClient
	instance            *hostCallbackInstance
	schedulerPickCancel bool
}

type rpcAuthProvider struct {
	*rpcPluginAdapter
	identifier          string
	identifiers         []string
	credentialProviders []string
	entries             []pluginapi.AuthProviderEntry
}

type rpcFrontendAuthProvider struct {
	*rpcPluginAdapter
}

type rpcProviderExecutor struct {
	*rpcPluginAdapter
	registeredIdentifier *string
}

type rpcThinkingApplier struct {
	*rpcPluginAdapter
}

type rpcQuotaProvider struct {
	*rpcPluginAdapter
	identifier string
}

type rpcError struct {
	Code              string
	message           string
	statusCode        int
	retryAfterSeconds int
	credentialScoped  bool
}

func (e rpcError) Error() string {
	return e.message
}

func (e rpcError) ErrorCode() string {
	return e.Code
}

func (e rpcError) StatusCode() int {
	return e.statusCode
}

func (e rpcError) IsCredentialScoped() bool {
	return e.credentialScoped || strings.EqualFold(strings.TrimSpace(e.Code), pluginabi.ErrorCodeCredentialQuota)
}

func (e rpcError) IsRequestScoped() bool {
	return !e.IsCredentialScoped() && strings.EqualFold(strings.TrimSpace(e.Code), pluginabi.ErrorCodeRequestScoped)
}

func (e rpcError) IsTransientRateLimit() bool {
	return !e.IsCredentialScoped() && strings.EqualFold(strings.TrimSpace(e.Code), pluginabi.ErrorCodeTransientRateLimit)
}

func (e rpcError) IsStreamTruncated() bool {
	return !e.IsCredentialScoped() && strings.EqualFold(strings.TrimSpace(e.Code), pluginabi.ErrorCodeStreamTruncated)
}

func (e rpcError) RetryAfter() *time.Duration {
	if e.retryAfterSeconds <= 0 {
		return nil
	}
	seconds := int64(e.retryAfterSeconds)
	maxSeconds := int64(1<<63-1) / int64(time.Second)
	if seconds > maxSeconds {
		seconds = maxSeconds
	}
	retryAfter := time.Duration(seconds) * time.Second
	return &retryAfter
}

func (e rpcError) SafeResponseHeaders() http.Header {
	retryAfter := e.RetryAfter()
	if retryAfter == nil {
		return nil
	}
	return http.Header{"Retry-After": []string{strconv.FormatInt(int64(*retryAfter/time.Second), 10)}}
}

type rpcResponseNormalizer struct {
	*rpcPluginAdapter
	method string
}

type rpcRequestBodyPatcher struct {
	*rpcPluginAdapter
	method string
}

func (p rpcRequestBodyPatcher) PatchRequestBody(ctx context.Context, body []byte) (pluginapi.RequestBodyPatchResponse, error) {
	return callPluginRaw[pluginapi.RequestBodyPatchResponse](ctx, p.client, p.method, body)
}

func registerRPCPlugin(ctx context.Context, host *Host, id string, client pluginClient, method string, configYAML []byte) (pluginapi.Plugin, error) {
	plugin, _, errRegister := registerRPCPluginWithOutcome(ctx, host, id, client, method, configYAML)
	return plugin, errRegister
}

func registerRPCPluginWithOutcome(ctx context.Context, host *Host, id string, client pluginClient, method string, configYAML []byte) (pluginapi.Plugin, bool, error) {
	if client == nil {
		return pluginapi.Plugin{}, false, fmt.Errorf("plugin client is nil")
	}
	resp, accepted, errCall := callPluginLifecycleRegistration(ctx, client, method, rpcLifecycleRequest{
		ConfigYAML:         bytes.Clone(configYAML),
		SchemaVersion:      pluginabi.SchemaVersion,
		MultiAuthProviders: pluginabi.SchemaVersion >= pluginabi.SchemaVersionMultiAuthProviders,
	})
	if errCall != nil {
		return pluginapi.Plugin{}, accepted, errCall
	}
	if resp.SchemaVersion > pluginabi.SchemaVersion {
		return pluginapi.Plugin{}, true, fmt.Errorf("plugin schema version %d is not supported", resp.SchemaVersion)
	}
	adapter := &rpcPluginAdapter{id: id, host: host, client: client, instance: pluginCallbackInstance(client)}
	schemaVersion := resp.SchemaVersion
	if schemaVersion == 0 {
		// Missing schema_version is treated as the original contract.
		schemaVersion = 1
	}
	plugin := pluginapi.Plugin{
		Metadata:      resp.Metadata,
		SchemaVersion: schemaVersion,
		Capabilities: pluginapi.Capabilities{
			FrontendAuthProviderExclusive: resp.Capabilities.FrontendAuthProvider && resp.Capabilities.FrontendAuthProviderExclusive,
			ExecutorModelScope:            resp.Capabilities.ExecutorModelScope,
			ExecutorAuthProviders:         append([]string(nil), resp.Capabilities.ExecutorAuthProviders...),
			ExecutorInputFormats:          append([]string(nil), resp.Capabilities.ExecutorInputFormats...),
			ExecutorOutputFormats:         append([]string(nil), resp.Capabilities.ExecutorOutputFormats...),
		},
	}
	if resp.Capabilities.ModelRegistrar {
		plugin.Capabilities.ModelRegistrar = adapter
	}
	if resp.Capabilities.ModelProvider {
		plugin.Capabilities.ModelProvider = adapter
	}
	if resp.Capabilities.AuthProvider {
		if errContext := ctx.Err(); errContext != nil {
			return pluginapi.Plugin{}, true, errContext
		}
		identifier, identifiers, credentialProviders, entries := callPluginAuthIdentifiers(ctx, adapter.client)
		if errContext := ctx.Err(); errContext != nil {
			return pluginapi.Plugin{}, true, errContext
		}
		plugin.Capabilities.AuthProvider = rpcAuthProvider{
			rpcPluginAdapter:    adapter,
			identifier:          identifier,
			identifiers:         identifiers,
			credentialProviders: credentialProviders,
			entries:             entries,
		}
	}
	if resp.Capabilities.FrontendAuthProvider {
		omitBody := resp.Capabilities.FrontendAuthProviderOmitBody || resp.Capabilities.FrontendAuthOmitBody
		plugin.Capabilities.FrontendAuthProvider = rpcFrontendAuthProvider{rpcPluginAdapter: adapter}
		plugin.Capabilities.FrontendAuthProviderOmitBody = omitBody
		plugin.Capabilities.FrontendAuthOmitBody = omitBody
	}
	if resp.Capabilities.Scheduler {
		plugin.Capabilities.Scheduler = adapter
		plugin.Capabilities.SchedulerAcrossPriorities = resp.Capabilities.SchedulerAcrossPriorities
		if schemaVersion >= pluginabi.SchemaVersionSchedulerPickCancel && resp.Capabilities.SchedulerPickCancel {
			adapter.schedulerPickCancel = true
			plugin.Capabilities.SchedulerPickCancel = true
		}
	}
	if resp.Capabilities.SchedulerContinuity {
		plugin.Capabilities.SchedulerContinuity = adapter
	}
	if schemaVersion >= pluginabi.SchemaVersionSessionBindingAdvisor && resp.Capabilities.SessionBindingAdvisor {
		plugin.Capabilities.SessionBindingAdvisor = adapter
		if resp.Capabilities.SchedulerPickCancel {
			adapter.schedulerPickCancel = true
			plugin.Capabilities.SchedulerPickCancel = true
		}
		if schemaVersion >= pluginabi.SchemaVersionSessionBindingOutcomeObserver && resp.Capabilities.SessionBindingOutcomeObserver {
			plugin.Capabilities.SessionBindingOutcomeObserver = adapter
		}
	}
	if schemaVersion >= pluginabi.SchemaVersionSessionBindingRestore && resp.Capabilities.SessionBindingRestorer {
		plugin.Capabilities.SessionBindingRestorer = adapter
	}
	if resp.Capabilities.ModelRouter {
		plugin.Capabilities.ModelRouter = adapter
	}
	if resp.Capabilities.Executor {
		executor := rpcProviderExecutor{rpcPluginAdapter: adapter}
		if len(plugin.Capabilities.ExecutorAuthProviders) != 0 {
			// Home dispatch advertises plugin readiness without calling into plugin code.
			respIdentifier, errIdentifier := callPlugin[rpcIdentifierResponse](ctx, client, pluginabi.MethodExecutorIdentifier, rpcEmptyResponse{})
			if errIdentifier != nil {
				return pluginapi.Plugin{}, true, fmt.Errorf("register plugin %s executor identifier: %w", id, errIdentifier)
			}
			identifier := strings.TrimSpace(respIdentifier.Identifier)
			executor.registeredIdentifier = &identifier
		}
		plugin.Capabilities.Executor = executor
	}
	if resp.Capabilities.RequestTranslator {
		plugin.Capabilities.RequestTranslator = adapter
	}
	if resp.Capabilities.RequestNormalizer {
		plugin.Capabilities.RequestNormalizer = adapter
	}
	if resp.Capabilities.RequestInterceptor {
		plugin.Capabilities.RequestInterceptor = adapter
		plugin.Capabilities.RequestInterceptorOmitBodyBefore = resp.Capabilities.RequestInterceptorOmitBodyBefore
		plugin.Capabilities.RequestInterceptorOmitBodyAfter = resp.Capabilities.RequestInterceptorOmitBodyAfter
	}
	if schemaVersion >= pluginabi.SchemaVersionRequestInterceptorBodyPatch {
		if resp.Capabilities.RequestBodyPatcherBefore || resp.Capabilities.RequestInterceptorPatchBodyBefore {
			plugin.Capabilities.RequestBodyPatcherBefore = rpcRequestBodyPatcher{
				rpcPluginAdapter: adapter,
				method:           pluginabi.MethodRequestPatchBodyBefore,
			}
			plugin.Capabilities.RequestInterceptorPatchBodyBefore = true
		}
		if resp.Capabilities.RequestBodyPatcherAfter || resp.Capabilities.RequestInterceptorPatchBodyAfter {
			plugin.Capabilities.RequestBodyPatcherAfter = rpcRequestBodyPatcher{
				rpcPluginAdapter: adapter,
				method:           pluginabi.MethodRequestPatchBodyAfter,
			}
			plugin.Capabilities.RequestInterceptorPatchBodyAfter = true
		}
	}
	if resp.Capabilities.RequestLifecyclePlugin {
		plugin.Capabilities.RequestLifecyclePlugin = adapter
	}
	if resp.Capabilities.ResponseTranslator {
		plugin.Capabilities.ResponseTranslator = adapter
	}
	if resp.Capabilities.ResponseBeforeTranslator {
		plugin.Capabilities.ResponseBeforeTranslator = rpcResponseNormalizer{rpcPluginAdapter: adapter, method: pluginabi.MethodResponseNormalizeBefore}
	}
	if resp.Capabilities.ResponseAfterTranslator {
		plugin.Capabilities.ResponseAfterTranslator = rpcResponseNormalizer{rpcPluginAdapter: adapter, method: pluginabi.MethodResponseNormalizeAfter}
	}
	if resp.Capabilities.ResponseInterceptor {
		plugin.Capabilities.ResponseInterceptor = adapter
		plugin.Capabilities.ResponseInterceptorOmitRequestBodies = resp.Capabilities.ResponseInterceptorOmitRequestBodies
	}
	if resp.Capabilities.StreamChunkInterceptor {
		plugin.Capabilities.StreamChunkInterceptor = adapter
		plugin.Capabilities.StreamChunkOmitRequestBodiesOnHeaderInit = resp.Capabilities.StreamChunkOmitRequestBodiesOnHeaderInit
	}
	if resp.Capabilities.WebSocketResponseObserver {
		plugin.Capabilities.WebSocketResponseObserver = adapter
	}
	if resp.Capabilities.CompactionProvider {
		plugin.Capabilities.CompactionProvider = adapter
	}
	if resp.Capabilities.ThinkingApplier {
		plugin.Capabilities.ThinkingApplier = rpcThinkingApplier{rpcPluginAdapter: adapter}
	}
	if resp.Capabilities.UsagePlugin {
		plugin.Capabilities.UsagePlugin = adapter
	}
	if resp.Capabilities.CommandLinePlugin {
		plugin.Capabilities.CommandLinePlugin = adapter
	}
	if resp.Capabilities.ManagementAPI {
		plugin.Capabilities.ManagementAPI = adapter
	}
	if schemaVersion >= pluginabi.SchemaVersionDataPlaneAPI && resp.Capabilities.DataPlaneAPI {
		plugin.Capabilities.DataPlaneAPI = adapter
	}
	if resp.Capabilities.QuotaProvider {
		if errContext := ctx.Err(); errContext != nil {
			return pluginapi.Plugin{}, true, errContext
		}
		identifier := callPluginIdentifier(ctx, adapter.client, pluginabi.MethodQuotaIdentifier)
		if errContext := ctx.Err(); errContext != nil {
			return pluginapi.Plugin{}, true, errContext
		}
		plugin.Capabilities.QuotaProvider = rpcQuotaProvider{
			rpcPluginAdapter: adapter,
			identifier:       identifier,
		}
	}
	return plugin, true, nil
}

func callPluginLifecycleRegistration(ctx context.Context, client pluginClient, method string, request rpcLifecycleRequest) (rpcRegistration, bool, error) {
	var zero rpcRegistration
	if b, ok := asBinary(client); ok {
		return callBinary[rpcRegistration](ctx, b, method, request)
	}
	rawRequest, errMarshal := json.Marshal(sanitizePluginRequest(request))
	if errMarshal != nil {
		return zero, false, fmt.Errorf("marshal plugin request %s: %w", method, errMarshal)
	}
	rawResp, errCall := client.Call(ctx, method, rawRequest)
	if errCall != nil {
		return zero, false, errCall
	}
	var envelope pluginabi.Envelope
	if errUnmarshal := json.Unmarshal(rawResp, &envelope); errUnmarshal != nil {
		return zero, true, fmt.Errorf("decode plugin envelope %s: %w", method, errUnmarshal)
	}
	out, errDecode := decodeEnvelopeResult[rpcRegistration](envelope)
	if errDecode != nil {
		if !envelope.OK {
			return zero, false, errDecode
		}
		return zero, true, fmt.Errorf("decode plugin result %s: %w", method, errDecode)
	}
	return out, true, nil
}

func callPlugin[T any](ctx context.Context, client pluginClient, method string, request any) (T, error) {
	var zero T
	if b, ok := asBinary(client); ok {
		v, _, err := callBinary[T](ctx, b, method, request)
		return v, err
	}
	rawRequest, errMarshal := json.Marshal(sanitizePluginRequest(request))
	if errMarshal != nil {
		return zero, fmt.Errorf("marshal plugin request %s: %w", method, errMarshal)
	}
	return callPluginRaw[T](ctx, client, method, rawRequest)
}

func callPluginRaw[T any](ctx context.Context, client pluginClient, method string, rawRequest []byte) (T, error) {
	var zero T
	if b, ok := asBinary(client); ok {
		v, _, err := callBinary[T](ctx, b, method, rpcPatchInput{Body: rawRequest})
		return v, err
	}
	rawResp, errCall := client.Call(ctx, method, rawRequest)
	if errCall != nil {
		return zero, errCall
	}
	var envelope pluginabi.Envelope
	if errUnmarshal := json.Unmarshal(rawResp, &envelope); errUnmarshal != nil {
		return zero, fmt.Errorf("decode plugin envelope %s: %w", method, errUnmarshal)
	}
	out, errDecode := decodeEnvelopeResult[T](envelope)
	if errDecode != nil {
		if !envelope.OK {
			return zero, errDecode
		}
		return zero, fmt.Errorf("decode plugin result %s: %w", method, errDecode)
	}
	return out, nil
}

func sanitizePluginRequest(request any) any {
	switch req := request.(type) {
	case pluginapi.AuthLoginStartRequest:
		req.HTTPClient = nil
		return req
	case pluginapi.AuthLoginPollRequest:
		req.HTTPClient = nil
		return req
	case pluginapi.AuthRefreshRequest:
		req.HTTPClient = nil
		return req
	case pluginapi.AuthModelRequest:
		req.HTTPClient = nil
		return req
	case pluginapi.SchedulerPickRequest:
		req.Options.Metadata = sanitizePluginMetadata(req.Options.Metadata)
		for index := range req.Candidates {
			req.Candidates[index].Metadata = sanitizePluginMetadata(req.Candidates[index].Metadata)
		}
		return req
	case rpcSchedulerPickRequest:
		req.Options.Metadata = sanitizePluginMetadata(req.Options.Metadata)
		for index := range req.Candidates {
			req.Candidates[index].Metadata = sanitizePluginMetadata(req.Candidates[index].Metadata)
		}
		return req
	case pluginapi.SchedulerContinuityRequest:
		req.Options.Metadata = sanitizePluginMetadata(req.Options.Metadata)
		return req
	case pluginapi.ModelRouteRequest:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case pluginapi.ExecutorRequest:
		req.HTTPClient = nil
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case pluginapi.RequestInterceptRequest:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case pluginapi.RequestCompletion:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case pluginapi.ResponseInterceptRequest:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case pluginapi.StreamChunkInterceptRequest:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case pluginapi.WebSocketResponseEvent:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case rpcRequestInterceptRequest:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case rpcModelRouteRequest:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case rpcRequestCompletion:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case rpcResponseInterceptRequest:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case rpcStreamChunkInterceptRequest:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case rpcWebSocketResponseEvent:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case pluginapi.CompactionRequest:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case rpcCompactionRequest:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case pluginapi.CompactionSealRequest:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case rpcCompactionSealRequest:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case pluginapi.CompactionExpandRequest:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case rpcCompactionExpandRequest:
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case pluginapi.ExecutorHTTPRequest:
		req.HTTPClient = nil
		return req
	case rpcExecutorRequest:
		req.HTTPClient = nil
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case pluginapi.QuotaFetchRequest:
		req.HTTPClient = nil
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case rpcQuotaFetchRequest:
		req.HTTPClient = nil
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case pluginapi.QuotaResetRequest:
		req.HTTPClient = nil
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	case rpcQuotaResetRequest:
		req.HTTPClient = nil
		req.Metadata = sanitizePluginMetadata(req.Metadata)
		return req
	default:
		return request
	}
}

func sanitizePluginMetadata(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]any, len(src))
	for key, value := range src {
		if sanitized, ok := sanitizePluginMetadataValue(value); ok {
			dst[key] = sanitized
		}
	}
	if len(dst) == 0 {
		return nil
	}
	return dst
}

func sanitizePluginMetadataValue(value any) (any, bool) {
	switch v := value.(type) {
	case nil, string, bool, float64, float32,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64:
		return value, true
	case map[string]any:
		return sanitizePluginMetadata(v), true
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			if sanitized, ok := sanitizePluginMetadataValue(item); ok {
				out = append(out, sanitized)
			}
		}
		return out, true
	default:
		// RPC metadata crosses a JSON envelope, so unsupported Go values are normalized to JSON-compatible shapes.
		raw, errMarshal := json.Marshal(value)
		if errMarshal != nil {
			return nil, false
		}
		var decoded any
		if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
			return nil, false
		}
		return decoded, true
	}
}

func decodeRPCEnvelope[T any](raw []byte) (T, error) {
	var zero T
	var envelope pluginabi.Envelope
	if errUnmarshal := json.Unmarshal(raw, &envelope); errUnmarshal != nil {
		return zero, errUnmarshal
	}
	return decodeEnvelopeResult[T](envelope)
}

func isPluginErrorEnvelope(raw []byte) bool {
	var envelope pluginabi.Envelope
	if errUnmarshal := json.Unmarshal(raw, &envelope); errUnmarshal != nil {
		return false
	}
	return !envelope.OK && envelope.Error != nil
}

func decodeEnvelopeResult[T any](envelope pluginabi.Envelope) (T, error) {
	var zero T
	if !envelope.OK {
		if envelope.Error != nil {
			message := strings.TrimSpace(envelope.Error.Message)
			if message == "" {
				message = "plugin call failed"
			}
			return zero, rpcError{
				Code:              strings.TrimSpace(envelope.Error.Code),
				message:           message,
				statusCode:        envelope.Error.HTTPStatus,
				retryAfterSeconds: envelope.Error.RetryAfterSeconds,
				credentialScoped:  envelope.Error.CredentialScoped,
			}
		}
		return zero, fmt.Errorf("plugin call failed")
	}
	if len(envelope.Result) == 0 {
		return zero, nil
	}
	var out T
	if errDecode := json.Unmarshal(envelope.Result, &out); errDecode != nil {
		return zero, errDecode
	}
	return out, nil
}

func marshalRPCEnvelope(result json.RawMessage) ([]byte, error) {
	if result == nil {
		result = json.RawMessage(`{}`)
	}
	return json.Marshal(pluginabi.Envelope{OK: true, Result: result})
}

func marshalRPCError(code, message string, httpStatus ...int) []byte {
	raw, _ := pluginabi.NewErrorEnvelope(code, message, httpStatus...)
	return raw
}

func (a *rpcPluginAdapter) openHostCallbackContext(ctx context.Context) (string, func()) {
	if a == nil || a.host == nil {
		return "", func() {}
	}
	return a.host.openCallbackContextForPluginInstance(ctx, a.id, a.instance)
}

func (a *rpcPluginAdapter) RegisterModels(ctx context.Context, req pluginapi.ModelRegistrationRequest) (pluginapi.ModelRegistrationResponse, error) {
	return callPlugin[pluginapi.ModelRegistrationResponse](ctx, a.client, pluginabi.MethodModelRegister, req)
}

func (a *rpcPluginAdapter) StaticModels(ctx context.Context, req pluginapi.StaticModelRequest) (pluginapi.ModelResponse, error) {
	return callPlugin[pluginapi.ModelResponse](ctx, a.client, pluginabi.MethodModelStatic, req)
}

func (a *rpcPluginAdapter) ModelsForAuth(ctx context.Context, req pluginapi.AuthModelRequest) (pluginapi.ModelResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.ModelResponse](ctx, a.client, pluginabi.MethodModelForAuth, rpcAuthModelRequest{
		AuthModelRequest: req,
		HostCallbackID:   callbackID,
	})
}

func schedulerPickSelectionID(req *pluginapi.SchedulerPickRequest, ensure bool) string {
	if req == nil {
		return ""
	}
	if raw, ok := req.Options.Metadata[pluginapi.SelectionIDMetadataKey]; ok {
		if id, okStr := raw.(string); okStr {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				return trimmed
			}
		}
	}
	if !ensure {
		return ""
	}
	selectionID := uuid.NewString()
	meta := make(map[string]any, len(req.Options.Metadata)+1)
	for k, v := range req.Options.Metadata {
		meta[k] = v
	}
	meta[pluginapi.SelectionIDMetadataKey] = selectionID
	req.Options.Metadata = meta
	return selectionID
}

func (a *rpcPluginAdapter) notifySchedulerPickCancel(pluginMeta pluginapi.Metadata, selectionID string, cause error) {
	if a == nil || a.client == nil || strings.TrimSpace(selectionID) == "" {
		return
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			if a.host != nil {
				a.host.fusePlugin(a.id, pluginabi.MethodSchedulerPickCancel, recovered)
			}
		}
	}()
	cancelReq := pluginapi.SchedulerPickCancelRequest{
		Plugin:      pluginMeta,
		SelectionID: selectionID,
		Reason:      contextDoneReason(cause),
	}
	cancelCtx, cancelTimeout := context.WithTimeout(context.Background(), schedulerPickCancelTimeout)
	defer cancelTimeout()
	if _, errCancel := callPlugin[rpcEmptyResponse](cancelCtx, a.client, pluginabi.MethodSchedulerPickCancel, cancelReq); errCancel != nil && !errors.Is(errCancel, errPluginClientClosed) {
		log.WithField("plugin_id", a.id).WithError(errCancel).Debug("pluginhost: scheduler pick cancel notification failed")
	}
}

func (a *rpcPluginAdapter) Pick(ctx context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, error) {
	if ctx != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return pluginapi.SchedulerPickResponse{}, errCtx
		}
	}
	selectionID := schedulerPickSelectionID(&req, a != nil && a.schedulerPickCancel)
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	var stopCancel func() bool
	if a != nil && a.schedulerPickCancel && ctx != nil && selectionID != "" {
		cancelPluginMeta := clonePluginMetadata(req.Plugin)
		stopCancel = context.AfterFunc(ctx, func() {
			a.notifySchedulerPickCancel(cancelPluginMeta, selectionID, ctx.Err())
		})
	}
	cleanup := func() {
		if stopCancel != nil {
			stopCancel()
		}
		closeCallback()
	}
	callCtx, finishCall := withPluginCallFinish(ctx, cleanup)
	defer finishCall()

	resp, errCall := callPlugin[pluginapi.SchedulerPickResponse](callCtx, a.client, pluginabi.MethodSchedulerPick, rpcSchedulerPickRequest{
		SchedulerPickRequest: req,
		HostCallbackID:       callbackID,
	})
	if ctx != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return pluginapi.SchedulerPickResponse{}, errCtx
		}
	}
	return resp, errCall
}

func (a *rpcPluginAdapter) Continuity(ctx context.Context, req pluginapi.SchedulerContinuityRequest) (pluginapi.SchedulerContinuityResponse, error) {
	return callPlugin[pluginapi.SchedulerContinuityResponse](ctx, a.client, pluginabi.MethodSchedulerContinuity, req)
}

func (a *rpcPluginAdapter) RouteModel(ctx context.Context, req pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.ModelRouteResponse](ctx, a.client, pluginabi.MethodModelRoute, rpcModelRouteRequest{
		ModelRouteRequest: req,
		HostCallbackID:    callbackID,
	})
}

func callPluginIdentifier(ctx context.Context, client pluginClient, method string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	resp, errCall := callPlugin[rpcIdentifierResponse](ctx, client, method, rpcEmptyResponse{})
	if errCall != nil {
		return ""
	}
	return strings.TrimSpace(resp.Identifier)
}

func callPluginAuthIdentifiers(ctx context.Context, client pluginClient) (string, []string, []string, []pluginapi.AuthProviderEntry) {
	if ctx == nil {
		ctx = context.Background()
	}
	resp, errCall := callPlugin[rpcIdentifierResponse](ctx, client, pluginabi.MethodAuthIdentifier, rpcEmptyResponse{})
	if errCall != nil {
		return "", nil, nil, nil
	}
	primary := strings.TrimSpace(resp.Identifier)
	identifiers := make([]string, 0, 1+len(resp.Identifiers)+len(resp.Entries))
	if primary != "" {
		identifiers = append(identifiers, primary)
	}
	for _, item := range resp.Identifiers {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		if primary == "" {
			primary = trimmed
		}
		identifiers = append(identifiers, trimmed)
	}
	var entries []pluginapi.AuthProviderEntry
	if len(resp.Entries) > 0 {
		entries = make([]pluginapi.AuthProviderEntry, 0, len(resp.Entries))
		for _, item := range resp.Entries {
			normalizedIDs := normalizeAuthProviderIdentifiers(item.Identifier)
			if len(normalizedIDs) == 0 {
				continue
			}
			name := strings.TrimSpace(item.Name)
			logo := strings.TrimSpace(item.Logo)
			for _, id := range normalizedIDs {
				if primary == "" {
					primary = id
				}
				identifiers = append(identifiers, id)
				entries = append(entries, pluginapi.AuthProviderEntry{
					Identifier: id,
					Name:       name,
					Logo:       logo,
				})
			}
		}
		if len(entries) == 0 {
			entries = nil
		}
	}
	credentialProviders := make([]string, 0, len(resp.CredentialProviders))
	for _, item := range resp.CredentialProviders {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			credentialProviders = append(credentialProviders, trimmed)
		}
	}
	return primary, identifiers, credentialProviders, entries
}

func (a rpcAuthProvider) Identifier() string {
	return a.identifier
}

func (a rpcAuthProvider) Identifiers() []string {
	return append([]string(nil), a.identifiers...)
}

func (a rpcAuthProvider) AuthEntries() []pluginapi.AuthProviderEntry {
	return append([]pluginapi.AuthProviderEntry(nil), a.entries...)
}

func (a rpcAuthProvider) CredentialProviders() []string {
	return append([]string(nil), a.credentialProviders...)
}

func (a rpcFrontendAuthProvider) Identifier() string {
	return callPluginIdentifier(context.Background(), a.client, pluginabi.MethodFrontendAuthIdentifier)
}

func (a rpcProviderExecutor) Identifier() string {
	if a.registeredIdentifier != nil {
		return *a.registeredIdentifier
	}
	return callPluginIdentifier(context.Background(), a.client, pluginabi.MethodExecutorIdentifier)
}

func (a rpcThinkingApplier) Identifier() string {
	return callPluginIdentifier(context.Background(), a.client, pluginabi.MethodThinkingIdentifier)
}

func (a *rpcPluginAdapter) ParseAuth(ctx context.Context, req pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error) {
	return callPlugin[pluginapi.AuthParseResponse](ctx, a.client, pluginabi.MethodAuthParse, req)
}

func (a *rpcPluginAdapter) StartLogin(ctx context.Context, req pluginapi.AuthLoginStartRequest) (pluginapi.AuthLoginStartResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.AuthLoginStartResponse](ctx, a.client, pluginabi.MethodAuthLoginStart, rpcAuthLoginStartRequest{
		AuthLoginStartRequest: req,
		HostCallbackID:        callbackID,
	})
}

func (a *rpcPluginAdapter) PollLogin(ctx context.Context, req pluginapi.AuthLoginPollRequest) (pluginapi.AuthLoginPollResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.AuthLoginPollResponse](ctx, a.client, pluginabi.MethodAuthLoginPoll, rpcAuthLoginPollRequest{
		AuthLoginPollRequest: req,
		HostCallbackID:       callbackID,
	})
}

func (a *rpcPluginAdapter) RefreshAuth(ctx context.Context, req pluginapi.AuthRefreshRequest) (pluginapi.AuthRefreshResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.AuthRefreshResponse](ctx, a.client, pluginabi.MethodAuthRefresh, rpcAuthRefreshRequest{
		AuthRefreshRequest: req,
		HostCallbackID:     callbackID,
	})
}

func (a *rpcPluginAdapter) Authenticate(ctx context.Context, req pluginapi.FrontendAuthRequest) (pluginapi.FrontendAuthResponse, error) {
	return callPlugin[pluginapi.FrontendAuthResponse](ctx, a.client, pluginabi.MethodFrontendAuthAuthenticate, req)
}

func (a *rpcPluginAdapter) Execute(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.ExecutorResponse](ctx, a.client, pluginabi.MethodExecutorExecute, rpcExecutorRequest{
		ExecutorRequest: req,
		HostCallbackID:  callbackID,
	})
}

func (a *rpcPluginAdapter) CountTokens(ctx context.Context, req pluginapi.ExecutorRequest) (pluginapi.ExecutorResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.ExecutorResponse](ctx, a.client, pluginabi.MethodExecutorCountTokens, rpcExecutorRequest{
		ExecutorRequest: req,
		HostCallbackID:  callbackID,
	})
}

func (a *rpcPluginAdapter) HttpRequest(ctx context.Context, req pluginapi.ExecutorHTTPRequest) (pluginapi.ExecutorHTTPResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.ExecutorHTTPResponse](ctx, a.client, pluginabi.MethodExecutorHTTPRequest, rpcExecutorHTTPRequest{
		ExecutorHTTPRequest: req,
		HostCallbackID:      callbackID,
	})
}

func (a *rpcPluginAdapter) TranslateRequest(ctx context.Context, req pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error) {
	return callPlugin[pluginapi.PayloadResponse](ctx, a.client, pluginabi.MethodRequestTranslate, req)
}

func (a *rpcPluginAdapter) NormalizeRequest(ctx context.Context, req pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error) {
	return callPlugin[pluginapi.PayloadResponse](ctx, a.client, pluginabi.MethodRequestNormalize, req)
}

func (a *rpcPluginAdapter) InterceptRequestBeforeAuth(ctx context.Context, req pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.RequestInterceptResponse](ctx, a.client, pluginabi.MethodRequestInterceptBefore, rpcRequestInterceptRequest{
		RequestInterceptRequest: req,
		HostCallbackID:          callbackID,
	})
}

func (a *rpcPluginAdapter) InterceptRequestAfterAuth(ctx context.Context, req pluginapi.RequestInterceptRequest) (pluginapi.RequestInterceptResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.RequestInterceptResponse](ctx, a.client, pluginabi.MethodRequestInterceptAfter, rpcRequestInterceptRequest{
		RequestInterceptRequest: req,
		HostCallbackID:          callbackID,
	})
}

func (a *rpcPluginAdapter) HandleRequestComplete(ctx context.Context, completion pluginapi.RequestCompletion) error {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	_, errCall := callPlugin[rpcEmptyResponse](ctx, a.client, pluginabi.MethodRequestComplete, rpcRequestCompletion{
		RequestCompletion: completion,
		HostCallbackID:    callbackID,
	})
	return errCall
}

func (a *rpcPluginAdapter) TranslateResponse(ctx context.Context, req pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
	return callPlugin[pluginapi.PayloadResponse](ctx, a.client, pluginabi.MethodResponseTranslate, req)
}

func (a rpcResponseNormalizer) NormalizeResponse(ctx context.Context, req pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
	return callPlugin[pluginapi.PayloadResponse](ctx, a.client, a.method, req)
}

func (a *rpcPluginAdapter) InterceptResponse(ctx context.Context, req pluginapi.ResponseInterceptRequest) (pluginapi.ResponseInterceptResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.ResponseInterceptResponse](ctx, a.client, pluginabi.MethodResponseInterceptAfter, rpcResponseInterceptRequest{
		ResponseInterceptRequest: req,
		HostCallbackID:           callbackID,
	})
}

func (a *rpcPluginAdapter) InterceptStreamChunk(ctx context.Context, req pluginapi.StreamChunkInterceptRequest) (pluginapi.StreamChunkInterceptResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.StreamChunkInterceptResponse](ctx, a.client, pluginabi.MethodResponseInterceptStreamChunk, rpcStreamChunkInterceptRequest{
		StreamChunkInterceptRequest: req,
		HostCallbackID:              callbackID,
	})
}

func (a *rpcPluginAdapter) ObserveSessionBindingOutcome(ctx context.Context, event pluginapi.SessionBindingOutcomeEvent) error {
	if a == nil || a.client == nil {
		return nil
	}
	_, errCall := callPlugin[rpcEmptyResponse](ctx, a.client, pluginabi.MethodSessionBindingOutcome, event)
	return errCall
}

func (a *rpcPluginAdapter) LookupSessionBindingRestore(ctx context.Context, req pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, error) {
	if a == nil || a.client == nil {
		return pluginapi.SessionBindingRestoreLookupResponse{}, nil
	}
	return callPlugin[pluginapi.SessionBindingRestoreLookupResponse](ctx, a.client, pluginabi.MethodSessionBindingRestoreLookup, req)
}

func (a *rpcPluginAdapter) ObserveSessionBindingRestore(ctx context.Context, event pluginapi.SessionBindingRestoreEvent) error {
	if a == nil || a.client == nil {
		return nil
	}
	_, errCall := callPlugin[rpcEmptyResponse](ctx, a.client, pluginabi.MethodSessionBindingRestoreEvent, event)
	return errCall
}

func (a *rpcPluginAdapter) ReleaseSessionBindingRestore(ctx context.Context, event pluginapi.SessionBindingRestoreReleaseEvent) error {
	if a == nil || a.client == nil {
		return nil
	}
	_, errCall := callPlugin[rpcEmptyResponse](ctx, a.client, pluginabi.MethodSessionBindingRestoreRelease, event)
	return errCall
}

func (a *rpcPluginAdapter) ObserveWebSocketResponseEvent(ctx context.Context, event pluginapi.WebSocketResponseEvent) error {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	_, errCall := callPlugin[rpcEmptyResponse](ctx, a.client, pluginabi.MethodWebSocketResponseEvent, rpcWebSocketResponseEvent{
		WebSocketResponseEvent: event,
		HostCallbackID:         callbackID,
	})
	return errCall
}

func (a *rpcPluginAdapter) Compact(ctx context.Context, req pluginapi.CompactionRequest) (pluginapi.CompactionResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.CompactionResponse](ctx, a.client, pluginabi.MethodCompactionCompact, rpcCompactionRequest{
		CompactionRequest: req,
		HostCallbackID:    callbackID,
	})
}

func (a *rpcPluginAdapter) SealCompaction(ctx context.Context, req pluginapi.CompactionSealRequest) (pluginapi.CompactionSealResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.CompactionSealResponse](ctx, a.client, pluginabi.MethodCompactionSeal, rpcCompactionSealRequest{
		CompactionSealRequest: req,
		HostCallbackID:        callbackID,
	})
}

func (a *rpcPluginAdapter) ExpandCompaction(ctx context.Context, req pluginapi.CompactionExpandRequest) (pluginapi.CompactionExpandResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.CompactionExpandResponse](ctx, a.client, pluginabi.MethodCompactionExpand, rpcCompactionExpandRequest{
		CompactionExpandRequest: req,
		HostCallbackID:          callbackID,
	})
}

func (a rpcThinkingApplier) ApplyThinking(ctx context.Context, req pluginapi.ThinkingApplyRequest) (pluginapi.PayloadResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.PayloadResponse](ctx, a.client, pluginabi.MethodThinkingApply, rpcThinkingApplyRequest{
		ThinkingApplyRequest: req,
		HostCallbackID:       callbackID,
	})
}

func (a *rpcPluginAdapter) HandleUsage(ctx context.Context, record pluginapi.UsageRecord) {
	if a == nil {
		return
	}
	if a.host != nil {
		a.host.dispatchPluginUsageRecord(ctx, a.id, record)
		return
	}
	_ = a.deliverUsage(ctx, record)
}

func (a *rpcPluginAdapter) deliverUsage(ctx context.Context, record pluginapi.UsageRecord) error {
	if a == nil {
		return nil
	}
	if _, errCall := callPlugin[rpcEmptyResponse](ctx, a.client, pluginabi.MethodUsageHandle, record); errCall != nil {
		log.Debugf("pluginhost: usage.handle to %s failed: %v", a.id, errCall)
		return errCall
	}
	return nil
}

func (a *rpcPluginAdapter) RegisterCommandLine(ctx context.Context, req pluginapi.CommandLineRegistrationRequest) (pluginapi.CommandLineRegistrationResponse, error) {
	return callPlugin[pluginapi.CommandLineRegistrationResponse](ctx, a.client, pluginabi.MethodCommandLineRegister, req)
}

func (a *rpcPluginAdapter) ExecuteCommandLine(ctx context.Context, req pluginapi.CommandLineExecutionRequest) (pluginapi.CommandLineExecutionResponse, error) {
	return callPlugin[pluginapi.CommandLineExecutionResponse](ctx, a.client, pluginabi.MethodCommandLineExecute, req)
}

func (a *rpcPluginAdapter) RegisterManagement(ctx context.Context, req pluginapi.ManagementRegistrationRequest) (pluginapi.ManagementRegistrationResponse, error) {
	resp, errCall := callPlugin[rpcManagementRegistrationResponse](ctx, a.client, pluginabi.MethodManagementRegister, req)
	if errCall != nil {
		return pluginapi.ManagementRegistrationResponse{}, errCall
	}
	routes := make([]pluginapi.ManagementRoute, 0, len(resp.Routes))
	for _, route := range resp.Routes {
		route.Handler = a
		routes = append(routes, route)
	}
	resources := make([]pluginapi.ResourceRoute, 0, len(resp.Resources))
	for _, route := range resp.Resources {
		route.Handler = a
		resources = append(resources, route)
	}
	return pluginapi.ManagementRegistrationResponse{Routes: routes, Resources: resources}, nil
}

func (a *rpcPluginAdapter) HandleManagement(ctx context.Context, req pluginapi.ManagementRequest) (pluginapi.ManagementResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.ManagementResponse](ctx, a.client, pluginabi.MethodManagementHandle, rpcManagementRequest{
		ManagementRequest: req,
		HostCallbackID:    callbackID,
	})
}

func (a *rpcPluginAdapter) RegisterDataPlane(ctx context.Context, req pluginapi.DataPlaneRegistrationRequest) (pluginapi.DataPlaneRegistrationResponse, error) {
	resp, errCall := callPlugin[rpcDataPlaneRegistrationResponse](ctx, a.client, pluginabi.MethodDataPlaneRegister, req)
	if errCall != nil {
		return pluginapi.DataPlaneRegistrationResponse{}, errCall
	}
	routes := make([]pluginapi.DataPlaneRoute, 0, len(resp.Routes))
	for _, route := range resp.Routes {
		route.Handler = a
		routes = append(routes, route)
	}
	return pluginapi.DataPlaneRegistrationResponse{Routes: routes}, nil
}

func (a *rpcPluginAdapter) HandleDataPlane(ctx context.Context, req pluginapi.DataPlaneRequest) (pluginapi.DataPlaneResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.DataPlaneResponse](ctx, a.client, pluginabi.MethodDataPlaneHandle, rpcDataPlaneRequest{
		DataPlaneRequest: req,
		HostCallbackID:   callbackID,
	})
}

func (a rpcQuotaProvider) Identifier() string {
	return a.identifier
}

func (a rpcQuotaProvider) DescribeQuota(ctx context.Context, req pluginapi.QuotaDescribeRequest) (pluginapi.QuotaDescribeResponse, error) {
	return callPlugin[pluginapi.QuotaDescribeResponse](ctx, a.client, pluginabi.MethodQuotaDescribe, req)
}

func (a rpcQuotaProvider) FetchQuota(ctx context.Context, req pluginapi.QuotaFetchRequest) (pluginapi.QuotaFetchResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.QuotaFetchResponse](ctx, a.client, pluginabi.MethodQuotaFetch, rpcQuotaFetchRequest{
		QuotaFetchRequest: req,
		HostCallbackID:    callbackID,
	})
}

func (a rpcQuotaProvider) ResetQuota(ctx context.Context, req pluginapi.QuotaResetRequest) (pluginapi.QuotaResetResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.QuotaResetResponse](ctx, a.client, pluginabi.MethodQuotaReset, rpcQuotaResetRequest{
		QuotaResetRequest: req,
		HostCallbackID:    callbackID,
	})
}

func httpResponseFromPlugin(resp pluginapi.ExecutorHTTPResponse, req *http.Request) *http.Response {
	status := resp.StatusCode
	if status == 0 {
		status = http.StatusOK
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     cloneHeader(resp.Headers),
		Body:       io.NopCloser(bytes.NewReader(bytes.Clone(resp.Body))),
		Request:    req,
	}
}

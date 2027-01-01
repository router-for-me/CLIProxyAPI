package handlers

import (
	"bytes"
	stdctx "context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"golang.org/x/net/context"
)

// WebsocketCallerScopeKey holds the frontend-authenticated scope of a WebSocket turn.
const WebsocketCallerScopeKey = "cliproxy.websocket_caller_scope"

// ExecuteStreamWithAuthManager executes a streaming request via the core auth manager.
// This path is the only supported execution route.
// The returned http.Header carries upstream response headers captured before streaming begins.
func (h *BaseAPIHandler) ExecuteStreamWithAuthManager(ctx context.Context, handlerType, modelName string, rawJSON []byte, alt string) (<-chan []byte, http.Header, <-chan *interfaces.ErrorMessage) {
	return h.executeStreamWithAuthManager(ctx, handlerType, modelName, rawJSON, alt, false)
}

// ExecutionPoolTarget holds the resolved execution route and candidate
// eligibility inputs so concurrent handlers can inspect pool availability
// against the exact execution target without re-reading gin.Context.
type ExecutionPoolTarget struct {
	Ctx       context.Context
	Providers []string
	Model     string
	Options   coreexecutor.Options
}

type executionPoolTargetCallbackContextKey struct{}

// WithExecutionPoolTargetCallback registers a callback invoked once stream
// execution has completed model routing and before-auth request interception,
// immediately before calling AuthManager.ExecuteStream.
func WithExecutionPoolTargetCallback(ctx context.Context, cb func(ExecutionPoolTarget)) context.Context {
	if ctx == nil || cb == nil {
		return ctx
	}
	return context.WithValue(ctx, executionPoolTargetCallbackContextKey{}, cb)
}

func notifyExecutionPoolTarget(ctx context.Context, target ExecutionPoolTarget) {
	if ctx == nil {
		return
	}
	if cb, _ := ctx.Value(executionPoolTargetCallbackContextKey{}).(func(ExecutionPoolTarget)); cb != nil {
		cb(target)
	}
}

func cloneExecutionPoolOptions(opts coreexecutor.Options) coreexecutor.Options {
	cloned := opts
	cloned.Headers = cloneHeader(opts.Headers)
	if opts.Query != nil {
		queryCopy := make(url.Values, len(opts.Query))
		for k, vals := range opts.Query {
			queryCopy[k] = append([]string(nil), vals...)
		}
		cloned.Query = queryCopy
	}
	if opts.Metadata != nil {
		metaCopy := maps.Clone(opts.Metadata)
		delete(metaCopy, coreexecutor.PinnedAuthMetadataKey)
		delete(metaCopy, coreexecutor.ExcludedAuthIDsMetadataKey)
		delete(metaCopy, coreexecutor.ExecutionSessionMetadataKey)
		delete(metaCopy, coreexecutor.SelectedAuthCallbackMetadataKey)
		delete(metaCopy, coreexecutor.FinalizedResponseFormatCallbackMetadataKey)
		cloned.Metadata = metaCopy
	}
	cloned.RequestBeforeAuthInterceptor = nil
	cloned.RequestAfterAuthInterceptor = nil
	cloned.WebSocketResponseObserver = nil
	cloned.CompactionHooks = nil
	return cloned
}

// ResolveExecutionPoolTarget resolves the execution providers, normalized model,
// and candidate-eligibility options for modelName using the same route logic as
// stream execution.
func (h *BaseAPIHandler) ResolveExecutionPoolTarget(ctx context.Context, handlerType, modelName string, rawJSON []byte) (ExecutionPoolTarget, bool) {
	if h == nil || h.AuthManager == nil {
		return ExecutionPoolTarget{}, false
	}
	originalRequestedModel := modelName
	execOptions := modelExecutionOptions{
		AllowSpeechModel: isModelExecutionSpeechProtocol(handlerType),
	}
	routeDecision, preparedRoute := preparedModelRouteFromContext(ctx, "")
	if !preparedRoute {
		routeDecision = h.applyModelRouter(ctx, handlerType, modelName, rawJSON, true, "", execOptions)
	}
	if routeDecision.ExecutorPluginID != "" {
		return ExecutionPoolTarget{}, false
	}
	providers, normalizedModel, errMsg := h.providersForExecution(modelName, originalRequestedModel, false, routeDecision, execOptions, ctx)
	if errMsg != nil {
		return ExecutionPoolTarget{}, false
	}
	providers = adjustExecutionProvidersForEntryProtocol(handlerType, providers)
	reqMeta := requestExecutionMetadata(ctx)
	delete(reqMeta, coreexecutor.PinnedAuthMetadataKey)
	delete(reqMeta, coreexecutor.ExcludedAuthIDsMetadataKey)
	delete(reqMeta, coreexecutor.ExecutionSessionMetadataKey)
	delete(reqMeta, coreexecutor.SelectedAuthCallbackMetadataKey)
	delete(reqMeta, coreexecutor.FinalizedResponseFormatCallbackMetadataKey)
	reqMeta[coreexecutor.RequestedModelMetadataKey] = originalRequestedModel
	addModelExecutionSourceMetadata(reqMeta, false)
	setReasoningEffortMetadata(reqMeta, handlerType, normalizedModel, rawJSON)
	setServiceTierMetadata(reqMeta, rawJSON)
	setGenerateMetadata(reqMeta, rawJSON)
	originalRequest := rawJSON
	if ctxOriginal := originalRequestFromContext(ctx); len(ctxOriginal) > 0 {
		originalRequest = ctxOriginal
	}
	responseProtocol := modelExecutionResponseProtocol(handlerType, handlerType)
	opts := coreexecutor.Options{
		Stream:          true,
		OriginalRequest: originalRequest,
		SourceFormat:    sdktranslator.FromString(handlerType),
		ResponseFormat:  sdktranslator.FromString(responseProtocol),
		Headers:         modelExecutionHeaders(ctx, nil),
		Query:           modelExecutionQuery(ctx, nil),
		Metadata:        reqMeta,
	}
	ctx = enrichContextWithSessionHierarchy(ctx, opts.Headers, rawJSON, opts.Metadata)
	return ExecutionPoolTarget{
		Ctx:       ctx,
		Providers: providers,
		Model:     normalizedModel,
		Options:   opts,
	}, true
}

// HasAlternativeExecutionTarget reports whether an alternative credential other
// than excludedAuthID can serve a replayed request for modelName.
func (h *BaseAPIHandler) HasAlternativeExecutionTarget(ctx context.Context, handlerType, modelName string, rawJSON []byte, excludedAuthID string) bool {
	target, ok := h.ResolveExecutionPoolTarget(ctx, handlerType, modelName, rawJSON)
	if !ok {
		return false
	}
	return h.AuthManager.HasAlternativeTargetForModel(target.Ctx, target.Providers, target.Model, target.Options, excludedAuthID)
}

// ExecuteImageStreamWithAuthManager executes a streaming OpenAI-compatible image endpoint request.
func (h *BaseAPIHandler) ExecuteImageStreamWithAuthManager(ctx context.Context, handlerType, modelName string, rawJSON []byte, alt string) (<-chan []byte, http.Header, <-chan *interfaces.ErrorMessage) {
	return h.executeStreamWithAuthManager(ctx, handlerType, modelName, rawJSON, alt, true)
}

func (h *BaseAPIHandler) streamWithPluginExecutor(ctx context.Context, entryProtocol, responseProtocol, modelName, originalRequestedModel string, rawJSON []byte, alt, executorPluginID string, execOptions modelExecutionOptions) (<-chan []byte, http.Header, <-chan *interfaces.ErrorMessage) {
	grant := execOptions.homeLocalExecutor
	if h.AuthManager != nil && h.AuthManager.HomeEnabled() && grant == nil {
		errChan := make(chan *interfaces.ErrorMessage, 1)
		errChan <- &interfaces.ErrorMessage{StatusCode: http.StatusServiceUnavailable, Error: fmt.Errorf("plugin executor routing is unavailable while Home is enabled")}
		close(errChan)
		return nil, nil, errChan
	}
	host := h.pluginExecutorHost()
	if host == nil {
		errChan := make(chan *interfaces.ErrorMessage, 1)
		errChan <- &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: fmt.Errorf("plugin executor host is unavailable")}
		close(errChan)
		return nil, nil, errChan
	}
	if grant != nil {
		ctx = grant.usageContext(ctx, originalRequestedModel)
	}
	execCtx, nestedTracker := withNestedExecutionTracker(coreusage.WithStream(ctx, true))
	execCtx, measurementCollector := helps.WithPluginUsageMeasurementCollector(execCtx)
	req, opts, lifecycle, interceptErr := h.preparePluginExecutorRequest(execCtx, entryProtocol, responseProtocol, modelName, originalRequestedModel, rawJSON, alt, true, execOptions)
	if interceptErr != nil {
		lifecycle.completeError(execCtx, interceptErr)
		errChan := make(chan *interfaces.ErrorMessage, 1)
		errChan <- interceptErr
		close(errChan)
		return nil, nil, errChan
	}
	req, opts, interceptErr = h.applyRequestInterceptorsAfterPluginExecutorRoute(execCtx, host, executorPluginID, entryProtocol, originalRequestedModel, lifecycle.requestID(), req, opts, execOptions.SkipInterceptorPluginID)
	if interceptErr != nil {
		lifecycle.completeError(execCtx, interceptErr)
		errChan := make(chan *interfaces.ErrorMessage, 1)
		errChan <- interceptErr
		close(errChan)
		return nil, nil, errChan
	}
	execCtx = enrichContextWithSessionHierarchy(execCtx, opts.Headers, req.Payload, opts.Metadata)
	if grant != nil {
		execCtx = grant.prepare(execCtx, &req, originalRequestedModel)
	}
	var reporter *helps.UsageReporter
	if !execOptions.InternalSource {
		reporter = helps.NewUsageReporter(execCtx, executorPluginID, modelName, nil)
		execCtx = reporter.Upstream.WithContext(execCtx)
		reporter.ApplyPluginExecutorAttribution(executorPluginID, nil)
		reporter.SetTranslatedReasoningEffort(req.Payload, entryProtocol)
		reporter.StartResponseTTFT()
	}
	var (
		streamResult *coreexecutor.StreamResult
		attribution  *pluginapi.UsageAttribution
		errStream    error
	)
	if attrHost, ok := host.(pluginExecutorAttributionHost); ok && attrHost != nil {
		streamResult, attribution, errStream = attrHost.ExecutePluginExecutorStreamWithAttribution(execCtx, executorPluginID, req, opts)
	} else {
		streamResult, errStream = host.ExecutePluginExecutorStream(execCtx, executorPluginID, req, opts)
	}
	if errStream != nil {
		finalMeasurements := measurementCollector.Finalize()
		if reporter != nil && !nestedTracker.hasNestedExecution() {
			if len(finalMeasurements) > 0 {
				reporter.PublishFailureWithDetail(execCtx, coreusage.Detail{Measurements: coreusage.MeasurementsPtr(finalMeasurements)}, errStream)
			} else {
				reporter.PublishFailure(execCtx, errStream)
			}
		}
		errMsg := executionErrorMessage(errStream)
		lifecycle.completeError(execCtx, errMsg)
		errChan := make(chan *interfaces.ErrorMessage, 1)
		errChan <- errMsg
		close(errChan)
		return nil, nil, errChan
	}
	if streamResult == nil {
		finalMeasurements := measurementCollector.Finalize()
		errMsg := &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: fmt.Errorf("plugin executor returned nil stream")}
		if reporter != nil && !nestedTracker.hasNestedExecution() {
			if len(finalMeasurements) > 0 {
				reporter.PublishFailureWithDetail(execCtx, coreusage.Detail{Measurements: coreusage.MeasurementsPtr(finalMeasurements)}, errMsg.Error)
			} else {
				reporter.PublishFailure(execCtx, errMsg.Error)
			}
		}
		lifecycle.completeError(execCtx, errMsg)
		errChan := make(chan *interfaces.ErrorMessage, 1)
		errChan <- errMsg
		close(errChan)
		return nil, nil, errChan
	}
	if reporter != nil && !nestedTracker.hasNestedExecution() {
		reporter.ApplyPluginExecutorAttribution(executorPluginID, attribution)
	}

	passthroughHeadersEnabled := executionPassthroughHeaders(h.CurrentConfig(), execOptions.InternalSource)
	interceptorHost := h.interceptorHost()
	skipInterceptorPluginID := execOptions.SkipInterceptorPluginID
	streamInterceptorsActive := streamInterceptorsEnabled(interceptorHost, skipInterceptorPluginID)
	isolatesRequestBodies := hostIsolatesInterceptorRequestBodies(interceptorHost)
	rawStreamHeaders := cloneHeader(streamResult.Headers)
	baseStreamHeaders := cloneHeader(streamResult.Headers)
	// Request headers and request bodies are stream-invariant. When the host isolates
	// request bodies atomically per snapshot, pass slices read-only with zero handler
	// clones; otherwise clone only when active non-skipped interceptors require them.
	var streamRequestHeaders http.Header
	var streamOriginalRequest []byte
	var streamRequestBody []byte
	var streamRequestBodiesSnapshotted bool
	streamPayloadCtx := ctx
	applyStreamHeaders := func(headers http.Header) {
		rawStreamHeaders = finalInterceptorHeaders(rawStreamHeaders, headers)
	}
	if streamInterceptorsActive {
		streamRequestHeaders = cloneHeader(opts.Headers)
		var headerInitOriginalRequest []byte
		var headerInitRequestBody []byte
		if isolatesRequestBodies {
			headerInitOriginalRequest = opts.OriginalRequest
			headerInitRequestBody = req.Payload
		} else {
			includeHeaderInitBodies := streamChunkHeaderInitIncludesRequestBody(interceptorHost, skipInterceptorPluginID)
			includePayloadBodies := streamChunkPayloadIncludesRequestBody(interceptorHost, skipInterceptorPluginID)
			if includePayloadBodies {
				streamOriginalRequest = cloneBytes(opts.OriginalRequest)
				streamRequestBody = cloneBytes(req.Payload)
				streamRequestBodiesSnapshotted = true
				if includeHeaderInitBodies {
					headerInitOriginalRequest = cloneBytes(streamOriginalRequest)
					headerInitRequestBody = cloneBytes(streamRequestBody)
				}
			} else if includeHeaderInitBodies {
				headerInitOriginalRequest = cloneBytes(opts.OriginalRequest)
				headerInitRequestBody = cloneBytes(req.Payload)
			}
		}
		intercepted := interceptStreamChunk(ctx, interceptorHost, pluginapi.StreamChunkInterceptRequest{
			RequestID:       lifecycle.requestID(),
			SourceFormat:    responseProtocol,
			Model:           modelName,
			RequestedModel:  originalRequestedModel,
			RequestHeaders:  cloneHeader(streamRequestHeaders),
			ResponseHeaders: cloneHeader(rawStreamHeaders),
			OriginalRequest: headerInitOriginalRequest,
			RequestBody:     headerInitRequestBody,
			ChunkIndex:      pluginapi.StreamChunkHeaderInitIndex,
			Metadata:        opts.Metadata,
		}, execOptions.SkipInterceptorPluginID)
		applyStreamHeaders(intercepted.Headers)
		// Snapshot synchronously before returning to the caller if a legacy (< v3)
		// stream interceptor is active after header-init; never retain caller-owned
		// request-body slices into the async stream goroutine.
		if !streamRequestBodiesSnapshotted && streamChunkPayloadIncludesRequestBody(interceptorHost, skipInterceptorPluginID) {
			streamOriginalRequest = cloneBytes(opts.OriginalRequest)
			streamRequestBody = cloneBytes(req.Payload)
			streamRequestBodiesSnapshotted = true
		}
		streamPayloadCtx = withStreamChunkPayloadRequestBodiesUnavailable(ctx, !streamRequestBodiesSnapshotted)
	}
	upstreamHeaders := downstreamHeadersAfterInterceptors(baseStreamHeaders, rawStreamHeaders, passthroughHeadersEnabled)
	if upstreamHeaders == nil && (passthroughHeadersEnabled || streamInterceptorsActive) {
		upstreamHeaders = make(http.Header)
	}

	dataChan := make(chan []byte)
	errChan := make(chan *interfaces.ErrorMessage, 1)
	var done <-chan struct{}
	if ctx != nil {
		done = ctx.Done()
	}
	chunks := streamResult.Chunks
	if chunks == nil {
		closed := make(chan coreexecutor.StreamChunk)
		close(closed)
		chunks = closed
	}
	var responseSSEValidator *sseJSONValidationState
	if responseProtocol == "openai-response" {
		responseSSEValidator = &sseJSONValidationState{}
	}
	stopDeliverySupport := coreusage.SupportStreamDelivery(execCtx)
	go func() {
		completionOutcome := pluginapi.RequestCompletionSucceeded
		completionStatus := http.StatusOK
		var completionErr error
		var streamUsage helps.StreamUsageBuffer
		var terminalDelivered bool
		var terminalBuf []byte
		defer func() {
			defer stopDeliverySupport()
			completionOutcome, completionStatus, completionErr = streamDeliveryCompletion(ctx, completionOutcome, completionStatus, completionErr)
			if terminalDelivered && errors.Is(completionErr, context.Canceled) {
				completionOutcome = pluginapi.RequestCompletionSucceeded
				completionStatus = http.StatusOK
				completionErr = nil
			}
			lifecycle.complete(completionOutcome, completionStatus, completionErr)
			finalMeasurements := measurementCollector.Finalize()
			if reporter != nil && !nestedTracker.hasNestedExecution() {
				if len(finalMeasurements) > 0 {
					streamUsage.ObserveMeasurements(finalMeasurements)
				}
				if completionOutcome != pluginapi.RequestCompletionSucceeded && completionErr != nil {
					if !streamUsage.PublishFailure(execCtx, reporter, completionErr) {
						reporter.PublishFailure(execCtx, completionErr)
					}
				} else {
					streamUsage.Publish(execCtx, reporter)
					reporter.EnsurePublished(execCtx)
				}
			}
		}()
		defer close(dataChan)
		defer close(errChan)
		chunkIndex := 0
		var historyChunks [][]byte
		for {
			chunk, ok, canceled := nextStreamChunk(ctx, nil, nil, chunks)
			if canceled {
				completionOutcome = pluginapi.RequestCompletionCanceled
				completionStatus = 0
				if ctx != nil {
					completionErr = ctx.Err()
				}
				return
			}
			if !ok {
				if responseSSEValidator != nil {
					if errValidate := responseSSEValidator.Finish(); errValidate != nil {
						completionOutcome = pluginapi.RequestCompletionFailed
						completionStatus = http.StatusBadGateway
						completionErr = errValidate
						select {
						case errChan <- &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: errValidate}:
						case <-done:
						}
					}
				}
				return
			}
			if chunk.Err != nil {
				errMsg := executionErrorMessage(chunk.Err)
				completionOutcome = pluginapi.RequestCompletionFailed
				completionStatus = errMsg.StatusCode
				completionErr = chunk.Err
				select {
				case errChan <- errMsg:
				case <-done:
				}
				return
			}
			if len(chunk.Payload) == 0 {
				continue
			}
			observePluginExecutorStreamTTFT(responseProtocol, reporter, chunk.Payload)
			observePluginExecutorStreamUsage(responseProtocol, chunk.Payload, &streamUsage)
			payload := cloneBytes(chunk.Payload)
			if streamInterceptorsActive {
				chunkReq := pluginapi.StreamChunkInterceptRequest{
					RequestID:       lifecycle.requestID(),
					SourceFormat:    responseProtocol,
					Model:           modelName,
					RequestedModel:  originalRequestedModel,
					RequestHeaders:  cloneHeader(streamRequestHeaders),
					ResponseHeaders: cloneHeader(rawStreamHeaders),
					Body:            payload,
					ChunkIndex:      chunkIndex,
					Metadata:        opts.Metadata,
				}
				// Re-evaluate each chunk so mid-stream plugin reloads stay correct.
				// Schema v5+ omits history here.
				if streamChunkPayloadIncludesHistory(interceptorHost, skipInterceptorPluginID) {
					chunkReq.HistoryChunks = cloneByteSlices(historyChunks)
				}
				// Schema v3+ omits bodies here. Only a private snapshot captured synchronously
				// before returning may be delivered on async payload chunks, so late-loaded
				// legacy plugins never read caller-reused buffers.
				if isolatesRequestBodies {
					chunkReq.OriginalRequest = streamOriginalRequest
					chunkReq.RequestBody = streamRequestBody
				} else if streamRequestBodiesSnapshotted && streamChunkPayloadIncludesRequestBody(interceptorHost, skipInterceptorPluginID) {
					chunkReq.OriginalRequest = cloneBytes(streamOriginalRequest)
					chunkReq.RequestBody = cloneBytes(streamRequestBody)
				}
				intercepted := interceptStreamChunk(streamPayloadCtx, interceptorHost, chunkReq, execOptions.SkipInterceptorPluginID)
				applyStreamHeaders(intercepted.Headers)
				if len(intercepted.Body) > 0 {
					payload = cloneBytes(intercepted.Body)
				}
				chunkIndex++
				if intercepted.DropChunk {
					continue
				}
			} else {
				chunkIndex++
			}
			if responseSSEValidator != nil {
				validatedPayload, errValidate := responseSSEValidator.AddChunk(payload)
				if errValidate != nil {
					completionOutcome = pluginapi.RequestCompletionFailed
					completionStatus = http.StatusBadGateway
					completionErr = errValidate
					select {
					case errChan <- &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: errValidate}:
					case <-done:
					}
					return
				}
				payload = validatedPayload
				if len(payload) == 0 {
					continue
				}
			}
			chunkIsTerminal := !terminalDelivered && helps.ObservePluginExecutorTerminalChunk(payload, &terminalBuf)
			var historyPayload []byte
			if streamInterceptorsActive && streamChunkPayloadIncludesHistory(interceptorHost, skipInterceptorPluginID) {
				historyPayload = cloneBytes(payload)
			}
			select {
			case dataChan <- payload:
				if chunkIsTerminal {
					terminalDelivered = true
					terminalBuf = nil
				}
				if len(historyPayload) > 0 {
					historyChunks = appendStreamInterceptorHistory(historyChunks, historyPayload)
				}
			case <-done:
				completionOutcome = pluginapi.RequestCompletionCanceled
				completionStatus = 0
				if ctx != nil {
					completionErr = ctx.Err()
				}
				return
			}
		}
	}()
	return dataChan, upstreamHeaders, errChan
}

func (h *BaseAPIHandler) executeStreamWithAuthManager(ctx context.Context, handlerType, modelName string, rawJSON []byte, alt string, allowImageModel bool) (<-chan []byte, http.Header, <-chan *interfaces.ErrorMessage) {
	return h.executeStreamWithAuthManagerFormats(ctx, handlerType, handlerType, modelName, rawJSON, alt, allowImageModel, modelExecutionOptions{})
}

// isAuthNotFoundError reports whether retryErr is the "no credential left"
// error rather than an availability/cooldown error.
func isAuthNotFoundError(err error) bool {
	var authErr *coreauth.Error
	if !errors.As(err, &authErr) || authErr == nil {
		return false
	}
	return strings.TrimSpace(authErr.Code) == "auth_not_found"
}

// bootstrapFailedAuthID returns the credential that served the failed bootstrap
// stream. The selected-auth callback is authoritative because the manager
// publishes the ID into its own metadata clone; opts.Metadata is only a fallback
// for callers that pre-populate it.
func bootstrapFailedAuthID(selectedAuthID string, opts coreexecutor.Options) string {
	if trimmed := strings.TrimSpace(selectedAuthID); trimmed != "" {
		return trimmed
	}
	if fromMetadata, _ := opts.Metadata[coreexecutor.SelectedAuthMetadataKey].(string); strings.TrimSpace(fromMetadata) != "" {
		return strings.TrimSpace(fromMetadata)
	}
	return ""
}

func (h *BaseAPIHandler) executeStreamWithAuthManagerFormats(ctx context.Context, entryProtocol, exitProtocol, modelName string, rawJSON []byte, alt string, allowImageModel bool, execOptions modelExecutionOptions) (<-chan []byte, http.Header, <-chan *interfaces.ErrorMessage) {
	originalRequestedModel := modelName
	if h != nil && h.AuthManager != nil {
		ctx = h.AuthManager.WithProviderAttemptBudget(ctx)
	}
	// The manager publishes the selected credential into its own metadata clone,
	// so the handler cannot read it back after ExecuteStream returns. Observe it
	// through the existing callback channel without displacing a callback the
	// caller already installed (websocket pinning, steering, video binding).
	// A streaming plugin may run several model callbacks in parallel, and each of
	// them publishes through this chain, so the observed ID needs a lock.
	var selectedAuthMu sync.Mutex
	selectedAuthID := ""
	setSelectedAuthID := func(authID string) {
		selectedAuthMu.Lock()
		selectedAuthID = authID
		selectedAuthMu.Unlock()
	}
	currentSelectedAuthID := func() string {
		selectedAuthMu.Lock()
		defer selectedAuthMu.Unlock()
		return selectedAuthID
	}
	previousSelectedAuthCallback := selectedAuthIDCallbackFromContext(ctx)
	ctx = WithSelectedAuthIDCallback(ctx, func(authID string) {
		if trimmed := strings.TrimSpace(authID); trimmed != "" {
			setSelectedAuthID(trimmed)
		}
		if previousSelectedAuthCallback != nil {
			previousSelectedAuthCallback(authID)
		}
	})
	// Speech-only models are reachable solely through the speech entry protocol.
	execOptions.AllowSpeechModel = isModelExecutionSpeechProtocol(entryProtocol)
	var routeDecision modelRouteDecision
	if !h.isHomeLocalExecutorModel(modelName) {
		var preparedRoute bool
		routeDecision, preparedRoute = preparedModelRouteFromContext(ctx, execOptions.SkipRouterPluginID)
		if !preparedRoute {
			routeDecision = h.applyModelRouter(ctx, entryProtocol, modelName, rawJSON, true, alt, execOptions)
		}
	}
	responseProtocol := modelExecutionResponseProtocol(entryProtocol, exitProtocol)
	if errMsg := validateForcedProviderRoute(entryProtocol, execOptions, routeDecision); errMsg != nil {
		errChan := make(chan *interfaces.ErrorMessage, 1)
		errChan <- errMsg
		close(errChan)
		return nil, nil, errChan
	}
	if routeDecision.ExecutorPluginID != "" {
		return h.streamWithPluginExecutor(ctx, entryProtocol, responseProtocol, modelName, originalRequestedModel, rawJSON, alt, routeDecision.ExecutorPluginID, execOptions)
	}
	providers, normalizedModel, errMsg := h.providersForExecution(modelName, originalRequestedModel, allowImageModel, routeDecision, execOptions, ctx)
	if errMsg != nil {
		errChan := make(chan *interfaces.ErrorMessage, 1)
		errChan <- errMsg
		close(errChan)
		return nil, nil, errChan
	}
	providers = adjustExecutionProvidersForEntryProtocol(entryProtocol, providers)
	explicitProvider := strings.TrimSpace(execOptions.ForcedProvider) != "" || strings.TrimSpace(routeDecision.Provider) != ""
	providers, errMsg = filterExecutionProvidersForOpenAIImage(entryProtocol, normalizedModel, originalRequestedModel, providers, explicitProvider)
	if errMsg != nil {
		errChan := make(chan *interfaces.ErrorMessage, 1)
		errChan <- errMsg
		close(errChan)
		return nil, nil, errChan
	}
	reqMeta := requestExecutionMetadata(ctx)
	if execOptions.Path != "" {
		reqMeta[coreexecutor.RequestPathMetadataKey] = execOptions.Path
	}
	addCallerScopeMetadata(reqMeta, execOptions.CallerScope)
	reqMeta[coreexecutor.RequestedModelMetadataKey] = originalRequestedModel
	addAuthSelectionModelMetadata(reqMeta, execOptions.AuthSelectionModel)
	addModelExecutionSourceMetadata(reqMeta, execOptions.InternalSource)
	setReasoningEffortMetadata(reqMeta, entryProtocol, normalizedModel, rawJSON)
	setServiceTierMetadata(reqMeta, rawJSON)
	setGenerateMetadata(reqMeta, rawJSON)
	payload := rawJSON
	if len(payload) == 0 {
		payload = nil
	}
	req := coreexecutor.Request{
		Model:   normalizedModel,
		Payload: payload,
	}
	originalRequest := rawJSON
	if ctxOriginal := originalRequestFromContext(ctx); len(ctxOriginal) > 0 {
		originalRequest = ctxOriginal
	}
	afterAuthCapture := &requestAfterAuthCapture{}
	lifecycle := h.newRequestLifecycleTracker(ctx, entryProtocol, normalizedModel, originalRequestedModel, true, reqMeta, execOptions.SkipInterceptorPluginID)
	opts := coreexecutor.Options{
		Stream:                       true,
		Alt:                          alt,
		OriginalRequest:              originalRequest,
		SourceFormat:                 sdktranslator.FromString(entryProtocol),
		ResponseFormat:               sdktranslator.FromString(responseProtocol),
		Headers:                      modelExecutionHeaders(ctx, execOptions.Headers),
		Query:                        modelExecutionQuery(ctx, execOptions.Query),
		RequestBeforeAuthInterceptor: h.requestBeforeAuthInterceptor(lifecycle.requestID(), execOptions.SkipInterceptorPluginID),
		RequestAfterAuthInterceptor:  h.requestAfterAuthInterceptor(afterAuthCapture, lifecycle.requestID(), execOptions.SkipInterceptorPluginID),
		WebSocketResponseObserver:    h.webSocketResponseObserver(lifecycle.requestID(), execOptions.SkipInterceptorPluginID),
		CompactionHooks:              h.compactionHooks(lifecycle.requestID(), originalRequestedModel, execOptions.SkipInterceptorPluginID),
		ProxyURL:                     execOptions.ProxyURL,
	}
	if coreexecutor.DownstreamWebsocket(ctx) && execOptions.CallerScope == "" {
		if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil {
			value, _ := ginCtx.Get(WebsocketCallerScopeKey)
			if scope, captured := value.(string); captured {
				opts.WebsocketCallerScope = &scope
			}
		}
	}
	opts.Metadata = reqMeta
	ctx = enrichContextWithSessionHierarchy(ctx, opts.Headers, req.Payload, opts.Metadata)
	var interceptErr *interfaces.ErrorMessage
	req, opts, interceptErr = h.applyRequestInterceptorsBeforeAuth(ctx, entryProtocol, originalRequestedModel, lifecycle.requestID(), req, opts, execOptions.SkipInterceptorPluginID)
	if interceptErr != nil {
		lifecycle.completeError(ctx, interceptErr)
		errChan := make(chan *interfaces.ErrorMessage, 1)
		errChan <- interceptErr
		close(errChan)
		return nil, nil, errChan
	}
	grant, errGrant := h.authorizeHomeLocalExecution(ctx, modelName, opts, execOptions.SkipRouterPluginID)
	if errGrant == nil && grant != nil {
		errGrant = validateForcedProviderRoute(entryProtocol, execOptions, modelRouteDecision{ExecutorPluginID: grant.Plugin})
	}
	if errGrant != nil {
		lifecycle.completeError(ctx, errGrant)
		errChan := make(chan *interfaces.ErrorMessage, 1)
		errChan <- errGrant
		close(errChan)
		return nil, nil, errChan
	}
	if grant != nil {
		grant.request, grant.options, grant.lifecycle = req, opts, lifecycle
		execOptions.homeLocalExecutor = grant
		return h.streamWithPluginExecutor(ctx, entryProtocol, responseProtocol, grant.Model, originalRequestedModel, rawJSON, alt, grant.Plugin, execOptions)
	}
	ctx = coreauth.WithRequestContinuitySession(enrichContextWithSessionHierarchy(ctx, opts.Headers, req.Payload, opts.Metadata))
	notifyExecutionPoolTarget(ctx, ExecutionPoolTarget{
		Ctx:       stdctx.WithoutCancel(ctx),
		Providers: append([]string(nil), providers...),
		Model:     normalizedModel,
		Options:   cloneExecutionPoolOptions(opts),
	})
	streamResult, err := h.AuthManager.ExecuteStream(ctx, providers, req, opts)
	if err != nil {
		err = enrichAuthSelectionError(err, providers, normalizedModel)
		errMsg := executionErrorMessage(err)
		lifecycle.completeError(ctx, errMsg)
		errChan := make(chan *interfaces.ErrorMessage, 1)
		errChan <- errMsg
		close(errChan)
		return nil, nil, errChan
	}
	if streamResult == nil {
		errMsg := &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: fmt.Errorf("auth manager returned nil stream")}
		lifecycle.completeError(ctx, errMsg)
		errChan := make(chan *interfaces.ErrorMessage, 1)
		errChan <- errMsg
		close(errChan)
		return nil, nil, errChan
	}
	executedRequest := func() (coreexecutor.Request, coreexecutor.Options) {
		return afterAuthCapture.apply(req, opts)
	}
	if executedReq, executedOpts := executedRequest(); len(executedOpts.Headers) > 0 || len(executedReq.Payload) > 0 || len(executedOpts.Metadata) > 0 {
		ctx = enrichContextWithSessionHierarchy(ctx, executedOpts.Headers, executedReq.Payload, executedOpts.Metadata)
	}
	passthroughHeadersEnabled := executionPassthroughHeaders(h.CurrentConfig(), execOptions.InternalSource)
	interceptorHost := h.interceptorHost()
	skipInterceptorPluginID := execOptions.SkipInterceptorPluginID
	streamInterceptorsActive := streamInterceptorsEnabled(interceptorHost, skipInterceptorPluginID)
	isolatesRequestBodies := hostIsolatesInterceptorRequestBodies(interceptorHost)
	// Resolve bootstrap retries and header initialization before returning so the
	// returned header snapshot is never modified by the stream goroutine.
	rawStreamHeaders := cloneHeader(streamResult.Headers)
	baseStreamHeaders := cloneHeader(streamResult.Headers)
	chunks := streamResult.Chunks
	if chunks == nil {
		closed := make(chan coreexecutor.StreamChunk)
		close(closed)
		chunks = closed
	}
	streamClosedBeforeRead := false
	streamCanceledBeforeRead := false
	streamHeaderInitialized := false
	// Request headers/bodies are stream-invariant after after-auth capture. When the
	// host isolates request bodies atomically per snapshot, pass slices read-only with
	// zero handler clones; otherwise clone only when active non-skipped interceptors need them.
	var streamRequestHeaders http.Header
	var streamOriginalRequest []byte
	var streamRequestBody []byte
	var streamRequestBodiesSnapshotted bool
	streamPayloadCtx := ctx

	applyStreamHeaders := func(headers http.Header) {
		rawStreamHeaders = finalInterceptorHeaders(rawStreamHeaders, headers)
	}

	applyStreamHeaderInit := func() {
		if !streamInterceptorsActive || streamHeaderInitialized {
			return
		}
		executedReq, executedOpts := executedRequest()
		streamRequestHeaders = cloneHeader(executedOpts.Headers)
		var headerInitOriginalRequest []byte
		var headerInitRequestBody []byte
		if isolatesRequestBodies {
			streamOriginalRequest = nil
			streamRequestBody = nil
			streamRequestBodiesSnapshotted = false
			headerInitOriginalRequest = executedOpts.OriginalRequest
			headerInitRequestBody = executedReq.Payload
		} else {
			includeHeaderInitBodies := streamChunkHeaderInitIncludesRequestBody(interceptorHost, skipInterceptorPluginID)
			includePayloadBodies := streamChunkPayloadIncludesRequestBody(interceptorHost, skipInterceptorPluginID)
			if includePayloadBodies {
				streamOriginalRequest = cloneBytes(executedOpts.OriginalRequest)
				streamRequestBody = cloneBytes(executedReq.Payload)
				streamRequestBodiesSnapshotted = true
				if includeHeaderInitBodies {
					headerInitOriginalRequest = cloneBytes(streamOriginalRequest)
					headerInitRequestBody = cloneBytes(streamRequestBody)
				}
			} else {
				streamOriginalRequest = nil
				streamRequestBody = nil
				streamRequestBodiesSnapshotted = false
				if includeHeaderInitBodies {
					headerInitOriginalRequest = cloneBytes(executedOpts.OriginalRequest)
					headerInitRequestBody = cloneBytes(executedReq.Payload)
				}
			}
		}
		intercepted := interceptStreamChunk(ctx, interceptorHost, pluginapi.StreamChunkInterceptRequest{
			RequestID:       lifecycle.requestID(),
			SourceFormat:    responseProtocol,
			Model:           normalizedModel,
			RequestedModel:  originalRequestedModel,
			RequestHeaders:  cloneHeader(streamRequestHeaders),
			ResponseHeaders: cloneHeader(rawStreamHeaders),
			OriginalRequest: headerInitOriginalRequest,
			RequestBody:     headerInitRequestBody,
			ChunkIndex:      pluginapi.StreamChunkHeaderInitIndex,
			Metadata:        executedOpts.Metadata,
		}, execOptions.SkipInterceptorPluginID)
		applyStreamHeaders(intercepted.Headers)
		// Snapshot synchronously before returning to the caller if a legacy (< v3)
		// stream interceptor is active after header-init; never retain caller-owned
		// request-body slices into the async stream goroutine.
		if !streamRequestBodiesSnapshotted && streamChunkPayloadIncludesRequestBody(interceptorHost, skipInterceptorPluginID) {
			streamOriginalRequest = cloneBytes(executedOpts.OriginalRequest)
			streamRequestBody = cloneBytes(executedReq.Payload)
			streamRequestBodiesSnapshotted = true
		}
		streamPayloadCtx = withStreamChunkPayloadRequestBodiesUnavailable(ctx, !streamRequestBodiesSnapshotted)
		streamHeaderInitialized = true
	}

	var responseSSEValidator *sseJSONValidationState
	if responseProtocol == "openai-response" {
		responseSSEValidator = &sseJSONValidationState{}
	}

	// Header initialization and retries are synchronous. Do not capture the full
	// request and options in the long-lived chunk transformer.
	streamMetadata := opts.Metadata
	transformStreamPayload := func(payload []byte, chunkIndex *int, historyChunks [][]byte) ([]byte, bool, *interfaces.ErrorMessage) {
		payload = cloneBytes(payload)
		if streamInterceptorsActive {
			chunkReq := pluginapi.StreamChunkInterceptRequest{
				RequestID:       lifecycle.requestID(),
				SourceFormat:    responseProtocol,
				Model:           normalizedModel,
				RequestedModel:  originalRequestedModel,
				RequestHeaders:  cloneHeader(streamRequestHeaders),
				ResponseHeaders: cloneHeader(rawStreamHeaders),
				Body:            payload,
				ChunkIndex:      *chunkIndex,
				Metadata:        streamMetadata,
			}
			// Re-evaluate each chunk so mid-stream plugin reloads stay correct.
			// Schema v5+ omits history here.
			if streamChunkPayloadIncludesHistory(interceptorHost, skipInterceptorPluginID) {
				chunkReq.HistoryChunks = cloneByteSlices(historyChunks)
			}
			// Schema v3+ omits bodies here. Only a private snapshot captured synchronously
			// before returning may be delivered on async payload chunks, so late-loaded
			// legacy plugins never read caller-reused buffers.
			if isolatesRequestBodies {
				chunkReq.OriginalRequest = streamOriginalRequest
				chunkReq.RequestBody = streamRequestBody
			} else if streamRequestBodiesSnapshotted && streamChunkPayloadIncludesRequestBody(interceptorHost, skipInterceptorPluginID) {
				chunkReq.OriginalRequest = cloneBytes(streamOriginalRequest)
				chunkReq.RequestBody = cloneBytes(streamRequestBody)
			}
			intercepted := interceptStreamChunk(streamPayloadCtx, interceptorHost, chunkReq, execOptions.SkipInterceptorPluginID)
			applyStreamHeaders(intercepted.Headers)
			if len(intercepted.Body) > 0 {
				payload = cloneBytes(intercepted.Body)
			}
			(*chunkIndex)++
			if intercepted.DropChunk {
				return nil, false, nil
			}
		} else {
			(*chunkIndex)++
		}
		if responseSSEValidator != nil {
			validatedPayload, errValidate := responseSSEValidator.AddChunk(payload)
			if errValidate != nil {
				return nil, false, &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: errValidate}
			}
			payload = validatedPayload
			if len(payload) == 0 {
				return nil, false, nil
			}
		}
		return payload, true, nil
	}

	var bootstrapPayload []byte
	var bootstrapPairedTerminalError bool
	bootstrapChunkIndex := 0
	var bootstrapHistoryChunks [][]byte
	var bootstrapStreamErr error
	var bootstrapErr *interfaces.ErrorMessage
	readInitialStreamChunks := func() {
		for {
			chunk, ok, canceled := nextStreamChunk(ctx, nil, nil, chunks)
			if canceled {
				streamCanceledBeforeRead = true
				return
			}
			if !ok {
				streamClosedBeforeRead = true
				applyStreamHeaderInit()
				return
			}
			if chunk.Err != nil {
				bootstrapStreamErr = chunk.Err
				return
			}
			if len(chunk.Payload) == 0 {
				continue
			}
			applyStreamHeaderInit()
			payload, deliverable, errMsg := transformStreamPayload(chunk.Payload, &bootstrapChunkIndex, bootstrapHistoryChunks)
			if errMsg != nil {
				bootstrapErr = errMsg
				return
			}
			if !deliverable {
				continue
			}
			bootstrapPayload = payload
			bootstrapPairedTerminalError = chunk.PairedTerminalError
			return
		}
	}

	bootstrapEligible := func(err error) bool {
		if coreauth.IsContinuityTerminatedError(err) ||
			coreauth.IsRequestStopError(err) ||
			coreauth.IsTOSViolationError(err) ||
			coreauth.IsTerminalAuthError(err) ||
			coreauth.IsStreamTruncatedError(err) ||
			coreauth.IsAntigravityTOSPoolPauseError(err) ||
			coreauth.IsUnclassifiedUnauthorizedError(err) {
			return false
		}
		if coreauth.IsAntigravityValidationRequiredError(err) && !coreauth.IsRequestScopedContinueError(err) {
			return false
		}
		status := statusFromError(err)
		if status == 0 {
			return true
		}
		switch status {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusPaymentRequired,
			http.StatusRequestTimeout, http.StatusTooManyRequests:
			return true
		default:
			return status >= http.StatusInternalServerError
		}
	}

	maxBootstrapRetries := StreamingBootstrapRetries(h.CurrentConfig())
	if h.AuthManager.HomeEnabled() {
		maxBootstrapRetries = 0
	}
	for bootstrapRetries := 0; !streamCanceledBeforeRead; {
		readInitialStreamChunks()
		if streamCanceledBeforeRead || ctx.Err() != nil || bootstrapErr != nil || bootstrapStreamErr == nil {
			break
		}
		// Charge the failed post-return stream before any early exit, so an outer
		// caller sharing the request budget (a WebSocket turn, or a further replay)
		// sees the attempt even when no bootstrap retry is configured.
		if h.AuthManager != nil {
			h.AuthManager.NoteProviderAttemptFailure(ctx, bootstrapFailedAuthID(currentSelectedAuthID(), opts), bootstrapStreamErr)
		}
		if bootstrapRetries >= maxBootstrapRetries || !bootstrapEligible(bootstrapStreamErr) {
			bootstrapErr = executionErrorMessage(bootstrapStreamErr)
			break
		}
		if h.AuthManager != nil {
			proceed, gateErr := h.AuthManager.EvaluatePreOutputStreamQuotaGate(ctx, providers, normalizedModel, opts, bootstrapStreamErr)
			if !proceed {
				if gateErr == nil {
					gateErr = bootstrapStreamErr
				}
				bootstrapErr = executionErrorMessage(gateErr)
				break
			}
		}
		bootstrapRetries++
		// The callback publishes the credential of the next attempt; clearing the
		// previous value keeps a failed selection from being charged again.
		setSelectedAuthID("")
		retryResult, retryErr := h.AuthManager.ExecuteStream(ctx, providers, req, opts)
		if retryErr != nil {
			switch {
			case isAuthNotFoundError(retryErr) && h.AuthManager != nil && h.AuthManager.ProviderAttemptBudgetExhausted(ctx):
				// The provider cap removed this request's remaining candidates, so
				// surface the real upstream error instead of auth_not_found.
				bootstrapErr = executionErrorMessage(bootstrapStreamErr)
			case isAuthSelectionUnavailable(retryErr) && executionErrorMessage(bootstrapStreamErr).StatusCode >= http.StatusInternalServerError:
				bootstrapErr = executionErrorMessage(bootstrapStreamErr)
			default:
				bootstrapErr = executionErrorMessage(enrichAuthSelectionError(retryErr, providers, normalizedModel))
			}
			break
		}
		if retryResult == nil {
			bootstrapErr = executionErrorMessage(fmt.Errorf("auth manager returned nil stream"))
			break
		}
		rawStreamHeaders = cloneHeader(retryResult.Headers)
		baseStreamHeaders = cloneHeader(retryResult.Headers)
		streamHeaderInitialized = false
		streamOriginalRequest = nil
		streamRequestBody = nil
		streamRequestBodiesSnapshotted = false
		streamPayloadCtx = ctx
		streamClosedBeforeRead = false
		bootstrapStreamErr = nil
		bootstrapPayload = nil
		bootstrapPairedTerminalError = false
		bootstrapChunkIndex = 0
		bootstrapHistoryChunks = nil
		if responseSSEValidator != nil {
			responseSSEValidator = &sseJSONValidationState{}
		}
		chunks = retryResult.Chunks
		if chunks == nil {
			closed := make(chan coreexecutor.StreamChunk)
			close(closed)
			chunks = closed
		}
	}

	upstreamHeaders := downstreamHeadersAfterInterceptors(baseStreamHeaders, rawStreamHeaders, passthroughHeadersEnabled)
	if upstreamHeaders == nil && (passthroughHeadersEnabled || streamInterceptorsActive) {
		upstreamHeaders = make(http.Header)
	}
	dataChan := make(chan []byte)
	errChan := make(chan *interfaces.ErrorMessage, 1)

	go func() {
		completionOutcome := pluginapi.RequestCompletionSucceeded
		completionStatus := http.StatusOK
		var completionErr error
		defer func() {
			completionOutcome, completionStatus, completionErr = streamDeliveryCompletion(ctx, completionOutcome, completionStatus, completionErr)
			lifecycle.complete(completionOutcome, completionStatus, completionErr)
		}()
		defer close(dataChan)
		defer close(errChan)
		if streamCanceledBeforeRead {
			completionOutcome = pluginapi.RequestCompletionCanceled
			completionStatus = 0
			if ctx != nil {
				completionErr = ctx.Err()
			}
			return
		}

		sendErr := func(msg *interfaces.ErrorMessage) bool {
			if ctx == nil {
				errChan <- msg
				return true
			}
			select {
			case <-ctx.Done():
				return false
			case errChan <- msg:
				return true
			}
		}

		sendData := func(chunk []byte, pairedTerminalError bool) bool {
			coreexecutor.RecordDuplexWebsocketDataChunk(ctx, pairedTerminalError)
			if ctx == nil {
				dataChan <- chunk
				return true
			}
			select {
			case <-ctx.Done():
				return false
			case dataChan <- chunk:
				return true
			}
		}

		if bootstrapErr != nil {
			completionOutcome = pluginapi.RequestCompletionFailed
			if bootstrapErr.DirectResponse {
				completionOutcome = pluginapi.RequestCompletionRejected
			}
			completionStatus = bootstrapErr.StatusCode
			completionErr = bootstrapErr.Error
			_ = sendErr(bootstrapErr)
			return
		}

		chunkIndex := bootstrapChunkIndex
		historyChunks := bootstrapHistoryChunks
		if bootstrapPayload != nil {
			if okSendData := sendData(bootstrapPayload, bootstrapPairedTerminalError); !okSendData {
				completionOutcome = pluginapi.RequestCompletionCanceled
				completionStatus = 0
				if ctx != nil {
					completionErr = ctx.Err()
				}
				return
			}
			if streamInterceptorsActive && streamChunkPayloadIncludesHistory(interceptorHost, skipInterceptorPluginID) {
				historyChunks = appendStreamInterceptorHistory(historyChunks, bootstrapPayload)
			}
		}
		for {
			chunk, ok, canceled := nextStreamChunk(ctx, nil, &streamClosedBeforeRead, chunks)
			if canceled {
				completionOutcome = pluginapi.RequestCompletionCanceled
				completionStatus = 0
				if ctx != nil {
					completionErr = ctx.Err()
				}
				return
			}
			if !ok {
				if responseSSEValidator != nil {
					if errValidate := responseSSEValidator.Finish(); errValidate != nil {
						errMsg := &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: errValidate}
						completionOutcome = pluginapi.RequestCompletionFailed
						completionStatus = errMsg.StatusCode
						completionErr = errMsg.Error
						_ = sendErr(errMsg)
					}
				}
				return
			}
			if chunk.Err != nil {
				errMsg := executionErrorMessage(chunk.Err)
				completionOutcome = pluginapi.RequestCompletionFailed
				completionStatus = errMsg.StatusCode
				completionErr = chunk.Err
				_ = sendErr(errMsg)
				return
			}
			if len(chunk.Payload) == 0 {
				continue
			}
			payload, deliverable, errMsg := transformStreamPayload(chunk.Payload, &chunkIndex, historyChunks)
			if errMsg != nil {
				completionOutcome = pluginapi.RequestCompletionFailed
				completionStatus = errMsg.StatusCode
				completionErr = errMsg.Error
				_ = sendErr(errMsg)
				return
			}
			if !deliverable {
				continue
			}
			if okSendData := sendData(payload, chunk.PairedTerminalError); !okSendData {
				completionOutcome = pluginapi.RequestCompletionCanceled
				completionStatus = 0
				if ctx != nil {
					completionErr = ctx.Err()
				}
				return
			}
			if streamInterceptorsActive && streamChunkPayloadIncludesHistory(interceptorHost, skipInterceptorPluginID) {
				historyChunks = appendStreamInterceptorHistory(historyChunks, payload)
			}
		}
	}()
	return dataChan, upstreamHeaders, errChan
}

type sseJSONValidationState struct {
	pending        []byte
	pendingErr     error
	prevEndsWithCR bool
}

func (s *sseJSONValidationState) AddChunk(chunk []byte) ([]byte, error) {
	if s.pendingErr != nil {
		errPending := s.pendingErr
		s.pendingErr = nil
		return nil, errPending
	}
	if len(chunk) == 0 {
		return nil, nil
	}
	if s.prevEndsWithCR {
		if chunk[0] == '\n' {
			chunk = chunk[1:]
		}
		s.prevEndsWithCR = false
	}
	if len(chunk) == 0 {
		return nil, nil
	}
	endsWithCR := chunk[len(chunk)-1] == '\r'
	chunk = bytes.ReplaceAll(chunk, []byte("\r\n"), []byte("\n"))
	chunk = bytes.ReplaceAll(chunk, []byte("\r"), []byte("\n"))
	s.prevEndsWithCR = endsWithCR
	if len(s.pending) > 0 && !bytes.HasSuffix(s.pending, []byte("\n")) && !bytes.HasPrefix(chunk, []byte("\n")) {
		first := bytes.TrimSpace(bytes.SplitN(chunk, []byte("\n"), 2)[0])
		if bytes.HasPrefix(first, []byte("data:")) || bytes.HasPrefix(first, []byte("event:")) {
			s.pending = append(s.pending, '\n')
		}
	}
	s.pending = append(s.pending, chunk...)

	var output []byte
	for {
		frameEnd := bytes.Index(s.pending, []byte("\n\n"))
		if frameEnd < 0 {
			break
		}
		frameEnd += 2
		frame := s.pending[:frameEnd]
		if errValidate := validateSSEFrameDataJSON(frame); errValidate != nil {
			if len(output) > 0 {
				s.pending = s.pending[:0]
				s.pendingErr = errValidate
				return output, nil
			}
			return nil, errValidate
		}
		output = append(output, frame...)
		copy(s.pending, s.pending[frameEnd:])
		s.pending = s.pending[:len(s.pending)-frameEnd]
	}

	if len(bytes.TrimSpace(s.pending)) == 0 {
		s.pending = s.pending[:0]
		return output, nil
	}
	payload, found := sseJSONValidationDataPayload(s.pending)
	payload = bytes.TrimSpace(payload)
	if !found || len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) || json.Valid(payload) {
		output = append(output, s.pending...)
		s.pending = s.pending[:0]
	}
	return output, nil
}

func (s *sseJSONValidationState) Finish() error {
	s.prevEndsWithCR = false
	if s.pendingErr != nil {
		errPending := s.pendingErr
		s.pendingErr = nil
		s.pending = nil
		return errPending
	}
	if len(bytes.TrimSpace(s.pending)) == 0 {
		s.pending = nil
		return nil
	}
	errValidate := validateSSEFrameDataJSON(s.pending)
	s.pending = nil
	return errValidate
}

func sseJSONValidationDataPayload(frame []byte) ([]byte, bool) {
	var payload []byte
	found := false
	for _, line := range bytes.Split(frame, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		if found {
			payload = append(payload, '\n')
		}
		payload = append(payload, bytes.TrimSpace(line[len("data:"):])...)
		found = true
	}
	return payload, found
}

func validateSSEFrameDataJSON(frame []byte) error {
	payload, found := sseJSONValidationDataPayload(frame)
	payload = bytes.TrimSpace(payload)
	if !found || len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) || json.Valid(payload) {
		return nil
	}
	const max = 512
	preview := payload
	if len(preview) > max {
		preview = preview[:max]
	}
	return fmt.Errorf("invalid SSE data JSON (len=%d): %q", len(payload), preview)
}

func validateSSEDataJSON(chunk []byte) error {
	state := &sseJSONValidationState{}
	if _, errAdd := state.AddChunk(chunk); errAdd != nil {
		return errAdd
	}
	return state.Finish()
}

// streamDeliveryCompletion reconciles execution cleanup with the HTTP outcome.
// Call only after closing output channels: the consumer may need EOF to finish.
func streamDeliveryCompletion(ctx context.Context, outcome pluginapi.RequestCompletionOutcome, status int, err error) (pluginapi.RequestCompletionOutcome, int, error) {
	if ctx == nil {
		return outcome, status, err
	}
	deliveryErr, tracked := coreusage.WaitStreamDelivery(ctx)
	if !tracked || (err != nil && !errors.Is(err, context.Canceled)) || outcome == pluginapi.RequestCompletionRejected {
		return outcome, status, err
	}
	if deliveryErr == nil {
		return pluginapi.RequestCompletionSucceeded, http.StatusOK, nil
	}
	if errors.Is(deliveryErr, context.Canceled) || errors.Is(deliveryErr, context.DeadlineExceeded) {
		return pluginapi.RequestCompletionCanceled, 0, deliveryErr
	}
	return pluginapi.RequestCompletionFailed, executionErrorMessage(deliveryErr).StatusCode, deliveryErr
}

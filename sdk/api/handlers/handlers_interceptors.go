package handlers

import (
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"golang.org/x/net/context"
)

// PluginInterceptorHost applies plugin interceptors around handler execution.
type PluginInterceptorHost interface {
	InterceptRequestBeforeAuth(context.Context, pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse
	InterceptRequestAfterAuth(context.Context, pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse
	InterceptResponse(context.Context, pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse
	InterceptStreamChunk(context.Context, pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse
}

type pluginInterceptorSkipHost interface {
	InterceptRequestBeforeAuthExcept(context.Context, pluginapi.RequestInterceptRequest, string) pluginapi.RequestInterceptResponse
	InterceptRequestAfterAuthExcept(context.Context, pluginapi.RequestInterceptRequest, string) pluginapi.RequestInterceptResponse
	InterceptResponseExcept(context.Context, pluginapi.ResponseInterceptRequest, string) pluginapi.ResponseInterceptResponse
	InterceptStreamChunkExcept(context.Context, pluginapi.StreamChunkInterceptRequest, string) pluginapi.StreamChunkInterceptResponse
}

type streamChunkPayloadRequestBodiesUnavailableKey struct{}

func withStreamChunkPayloadRequestBodiesUnavailable(ctx context.Context, unavailable bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !unavailable && !StreamChunkPayloadRequestBodiesUnavailable(ctx) {
		return ctx
	}
	return context.WithValue(ctx, streamChunkPayloadRequestBodiesUnavailableKey{}, unavailable)
}

// StreamChunkPayloadRequestBodiesUnavailable reports whether the current stream
// started without snapshotting request bodies for payload chunks (all active
// interceptors at header-init were schema v3+ and omitted them), so late-reloaded
// legacy (< v3) interceptors must defer to the next stream rather than receive nil bodies.
func StreamChunkPayloadRequestBodiesUnavailable(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	unavailable, _ := ctx.Value(streamChunkPayloadRequestBodiesUnavailableKey{}).(bool)
	return unavailable
}

// interceptorRequestBodyIsolator marks hosts that never mutate caller-owned
// OriginalRequest/RequestBody slices and resolve per-plugin omission, skipping,
// and in-process clone isolation atomically against a single active plugin snapshot.
// When supported, handlers pass read-only request-body slices directly without
// pre-cloning or splitting policy checks across separate snapshots.
type interceptorRequestBodyIsolator interface {
	IsolatesInterceptorRequestBodies() bool
}

func hostIsolatesInterceptorRequestBodies(host PluginInterceptorHost) bool {
	if host == nil {
		return false
	}
	if isolator, ok := host.(interceptorRequestBodyIsolator); ok {
		return isolator.IsolatesInterceptorRequestBodies()
	}
	return false
}

type responseInterceptorDetector interface {
	HasResponseInterceptors() bool
}

type responseInterceptorSkipDetector interface {
	HasResponseInterceptorsExcept(skipPluginID string) bool
}

// responseInterceptorRequestBodyPolicy reports whether any active response
// interceptor still requires OriginalRequest/RequestBody.
type responseInterceptorRequestBodyPolicy interface {
	ResponseInterceptorIncludesRequestBody() bool
}

type responseInterceptorSkipRequestBodyPolicy interface {
	ResponseInterceptorIncludesRequestBodyExcept(skipPluginID string) bool
}

type responseInterceptorSkipHost interface {
	InterceptResponseExcept(ctx context.Context, req pluginapi.ResponseInterceptRequest, skipPluginID string) pluginapi.ResponseInterceptResponse
}

type streamChunkInterceptorSkipHost interface {
	InterceptStreamChunkExcept(ctx context.Context, req pluginapi.StreamChunkInterceptRequest, skipPluginID string) pluginapi.StreamChunkInterceptResponse
}

func effectiveResponseSkipPluginID(host PluginInterceptorHost, skipPluginID string) string {
	skipPluginID = strings.TrimSpace(skipPluginID)
	if skipPluginID == "" {
		return ""
	}
	if _, ok := host.(responseInterceptorSkipHost); ok {
		return skipPluginID
	}
	return ""
}

func effectiveStreamSkipPluginID(host PluginInterceptorHost, skipPluginID string) string {
	skipPluginID = strings.TrimSpace(skipPluginID)
	if skipPluginID == "" {
		return ""
	}
	if _, ok := host.(streamChunkInterceptorSkipHost); ok {
		return skipPluginID
	}
	return ""
}

// responseInterceptorIncludesRequestBody returns true when at least one active
// response interceptor (excluding skipPluginID when the host supports response-phase
// skipping) needs OriginalRequest/RequestBody. Unknown hosts default to true.
func responseInterceptorIncludesRequestBody(host PluginInterceptorHost, skipPluginID string) bool {
	if host == nil {
		return false
	}
	if effectiveSkip := effectiveResponseSkipPluginID(host, skipPluginID); effectiveSkip != "" {
		if policy, ok := host.(responseInterceptorSkipRequestBodyPolicy); ok {
			return policy.ResponseInterceptorIncludesRequestBodyExcept(effectiveSkip)
		}
	}
	if policy, ok := host.(responseInterceptorRequestBodyPolicy); ok {
		return policy.ResponseInterceptorIncludesRequestBody()
	}
	if policy, ok := host.(responseInterceptorSkipRequestBodyPolicy); ok {
		return policy.ResponseInterceptorIncludesRequestBodyExcept("")
	}
	return true
}

type streamInterceptorDetector interface {
	HasStreamInterceptors() bool
}

type streamInterceptorSkipDetector interface {
	HasStreamInterceptorsExcept(skipPluginID string) bool
}

// streamChunkHeaderInitRequestBodyPolicy reports whether any active stream-chunk
// interceptor still requires OriginalRequest/RequestBody on StreamChunkHeaderInitIndex.
type streamChunkHeaderInitRequestBodyPolicy interface {
	StreamChunkHeaderInitIncludesRequestBody() bool
}

type streamChunkHeaderInitSkipRequestBodyPolicy interface {
	StreamChunkHeaderInitIncludesRequestBodyExcept(skipPluginID string) bool
}

// streamChunkHeaderInitIncludesRequestBody returns true when at least one active
// stream interceptor (excluding skipPluginID when the host supports stream-phase
// skipping) needs request bodies on header-init. Unknown hosts default to true.
func streamChunkHeaderInitIncludesRequestBody(host PluginInterceptorHost, skipPluginID string) bool {
	if host == nil {
		return false
	}
	if effectiveSkip := effectiveStreamSkipPluginID(host, skipPluginID); effectiveSkip != "" {
		if policy, ok := host.(streamChunkHeaderInitSkipRequestBodyPolicy); ok {
			return policy.StreamChunkHeaderInitIncludesRequestBodyExcept(effectiveSkip)
		}
	}
	if policy, ok := host.(streamChunkHeaderInitRequestBodyPolicy); ok {
		return policy.StreamChunkHeaderInitIncludesRequestBody()
	}
	if policy, ok := host.(streamChunkHeaderInitSkipRequestBodyPolicy); ok {
		return policy.StreamChunkHeaderInitIncludesRequestBodyExcept("")
	}
	return true
}

// streamChunkRequestBodyPolicy reports whether payload stream-chunk interceptors
// still require OriginalRequest/RequestBody (legacy schema_version < 3).
type streamChunkRequestBodyPolicy interface {
	StreamChunkPayloadIncludesRequestBody() bool
}

type streamChunkSkipRequestBodyPolicy interface {
	StreamChunkPayloadIncludesRequestBodyExcept(skipPluginID string) bool
}

// streamChunkPayloadIncludesRequestBody returns true when at least one active
// stream interceptor (excluding skipPluginID when the host supports stream-phase
// skipping) needs per-chunk request bodies. Evaluated per call so mid-stream
// plugin reloads stay correct. Unknown hosts default to true.
func streamChunkPayloadIncludesRequestBody(host PluginInterceptorHost, skipPluginID string) bool {
	if host == nil {
		return false
	}
	if effectiveSkip := effectiveStreamSkipPluginID(host, skipPluginID); effectiveSkip != "" {
		if policy, ok := host.(streamChunkSkipRequestBodyPolicy); ok {
			return policy.StreamChunkPayloadIncludesRequestBodyExcept(effectiveSkip)
		}
	}
	if policy, ok := host.(streamChunkRequestBodyPolicy); ok {
		return policy.StreamChunkPayloadIncludesRequestBody()
	}
	if policy, ok := host.(streamChunkSkipRequestBodyPolicy); ok {
		return policy.StreamChunkPayloadIncludesRequestBodyExcept("")
	}
	return true
}

// streamChunkHistoryPolicy reports whether payload stream-chunk interceptors
// still require HistoryChunks (legacy schema_version < 5).
type streamChunkHistoryPolicy interface {
	StreamChunkPayloadIncludesHistory() bool
}

type streamChunkSkipHistoryPolicy interface {
	StreamChunkPayloadIncludesHistoryExcept(skipPluginID string) bool
}

// streamChunkPayloadIncludesHistory returns true when at least one active
// stream interceptor (excluding skipPluginID when the host supports stream-phase
// skipping) needs per-chunk history chunks. Evaluated per call so mid-stream
// plugin reloads stay correct. Unknown hosts default to true.
func streamChunkPayloadIncludesHistory(host PluginInterceptorHost, skipPluginID string) bool {
	if host == nil {
		return false
	}
	if effectiveSkip := effectiveStreamSkipPluginID(host, skipPluginID); effectiveSkip != "" {
		if policy, ok := host.(streamChunkSkipHistoryPolicy); ok {
			return policy.StreamChunkPayloadIncludesHistoryExcept(effectiveSkip)
		}
	}
	if policy, ok := host.(streamChunkHistoryPolicy); ok {
		return policy.StreamChunkPayloadIncludesHistory()
	}
	if policy, ok := host.(streamChunkSkipHistoryPolicy); ok {
		return policy.StreamChunkPayloadIncludesHistoryExcept("")
	}
	return true
}

type requestInterceptorDetector interface {
	HasRequestInterceptors() bool
}

type requestLifecycleHost interface {
	CompleteRequest(context.Context, pluginapi.RequestCompletion)
}

type requestLifecycleSkipHost interface {
	CompleteRequestExcept(context.Context, pluginapi.RequestCompletion, string)
}

type webSocketResponseObserverHost interface {
	ObserveWebSocketResponseEvent(context.Context, pluginapi.WebSocketResponseEvent)
}

type webSocketResponseObserverSkipHost interface {
	ObserveWebSocketResponseEventExcept(context.Context, pluginapi.WebSocketResponseEvent, string)
}

type webSocketResponseObserverDetector interface {
	HasWebSocketResponseObservers() bool
}

func webSocketResponseObserversEnabled(host PluginInterceptorHost) bool {
	if host == nil {
		return false
	}
	if detector, ok := host.(webSocketResponseObserverDetector); ok {
		return detector.HasWebSocketResponseObservers()
	}
	return true
}

type compactionProviderHost interface {
	Compact(context.Context, pluginapi.CompactionRequest) (pluginapi.CompactionResponse, bool)
	SealCompaction(context.Context, pluginapi.CompactionSealRequest) (pluginapi.CompactionSealResponse, bool)
	ExpandCompaction(context.Context, pluginapi.CompactionExpandRequest) (pluginapi.CompactionExpandResponse, bool)
}

type compactionProviderSkipHost interface {
	CompactExcept(context.Context, pluginapi.CompactionRequest, string) (pluginapi.CompactionResponse, bool)
	SealCompactionExcept(context.Context, pluginapi.CompactionSealRequest, string) (pluginapi.CompactionSealResponse, bool)
	ExpandCompactionExcept(context.Context, pluginapi.CompactionExpandRequest, string) (pluginapi.CompactionExpandResponse, bool)
}

type compactionProviderDetector interface {
	HasCompactionProviders() bool
}

type compactionProviderSkipDetector interface {
	HasCompactionProvidersExcept(string) bool
}

func compactionProvidersEnabled(host PluginInterceptorHost, skipPluginID string) bool {
	if host == nil {
		return false
	}
	skipPluginID = strings.TrimSpace(skipPluginID)
	if skipPluginID != "" {
		if _, okSkip := host.(compactionProviderSkipHost); !okSkip {
			return false
		}
		if detector, ok := host.(compactionProviderSkipDetector); ok {
			return detector.HasCompactionProvidersExcept(skipPluginID)
		}
	}
	if detector, ok := host.(compactionProviderDetector); ok {
		return detector.HasCompactionProviders()
	}
	_, ok := host.(compactionProviderHost)
	return ok
}

type requestLifecycleTracker struct {
	once         sync.Once
	ctx          context.Context
	host         PluginInterceptorHost
	skipPluginID string
	completion   pluginapi.RequestCompletion
}

func (h *BaseAPIHandler) newRequestLifecycleTracker(ctx context.Context, sourceFormat, model, requestedModel string, stream bool, metadata map[string]any, skipPluginID string) *requestLifecycleTracker {
	var requestID string
	if metadata != nil {
		if existing, _ := metadata[coreexecutor.RequestIDMetadataKey].(string); strings.TrimSpace(existing) != "" {
			requestID = strings.TrimSpace(existing)
		}
	}
	if requestID == "" {
		requestID = coreauth.ContinuitySessionRequestID(ctx)
	}
	if requestID == "" {
		requestID = uuid.NewString()
	}
	traceID := logging.GetRequestID(ctx)
	if metadata != nil {
		if existing, _ := metadata[coreexecutor.RequestIDMetadataKey].(string); strings.TrimSpace(existing) == "" {
			metadata[coreexecutor.RequestIDMetadataKey] = requestID
		}
		if traceID != "" {
			if existing, _ := metadata[coreexecutor.TraceIDMetadataKey].(string); strings.TrimSpace(existing) == "" {
				metadata[coreexecutor.TraceIDMetadataKey] = traceID
			}
		}
	}
	return &requestLifecycleTracker{
		ctx:          ctx,
		host:         h.interceptorHost(),
		skipPluginID: skipPluginID,
		completion: pluginapi.RequestCompletion{
			RequestID:      requestID,
			TraceID:        traceID,
			SourceFormat:   sourceFormat,
			Model:          model,
			RequestedModel: requestedModel,
			Stream:         stream,
			StartedAt:      time.Now(),
			Metadata:       metadata,
		},
	}
}

func (t *requestLifecycleTracker) requestID() string {
	if t == nil {
		return ""
	}
	return t.completion.RequestID
}

func (t *requestLifecycleTracker) complete(outcome pluginapi.RequestCompletionOutcome, statusCode int, err error) {
	if t == nil {
		return
	}
	t.once.Do(func() {
		completion := t.completion
		completion.Outcome = outcome
		completion.StatusCode = statusCode
		completion.CompletedAt = time.Now()
		if err != nil {
			completion.Error = err.Error()
		}
		if t.skipPluginID != "" {
			if host, ok := t.host.(requestLifecycleSkipHost); ok {
				host.CompleteRequestExcept(t.ctx, completion, t.skipPluginID)
				return
			}
		}
		if host, ok := t.host.(requestLifecycleHost); ok {
			host.CompleteRequest(t.ctx, completion)
		}
	})
}

func (t *requestLifecycleTracker) completeError(ctx context.Context, msg *interfaces.ErrorMessage) {
	outcome := pluginapi.RequestCompletionFailed
	if msg != nil && msg.DirectResponse {
		outcome = pluginapi.RequestCompletionRejected
	} else if ctx != nil && ctx.Err() != nil {
		outcome = pluginapi.RequestCompletionCanceled
	}
	statusCode := 0
	var err error
	if msg != nil {
		statusCode = msg.StatusCode
		err = msg.Error
	}
	if outcome == pluginapi.RequestCompletionCanceled {
		statusCode = 0
	}
	t.complete(outcome, statusCode, err)
}

func normalizedTerminationStatus(statusCode int) int {
	if statusCode < http.StatusOK || statusCode > 599 {
		return http.StatusForbidden
	}
	return statusCode
}

func requestTerminationError(resp pluginapi.RequestInterceptResponse) *interfaces.ErrorMessage {
	return directTerminationError(resp.StatusCode, resp.ResponseHeaders, resp.ResponseBody)
}

func directTerminationError(statusCode int, headers http.Header, body []byte) *interfaces.ErrorMessage {
	return &interfaces.ErrorMessage{
		StatusCode:     normalizedTerminationStatus(statusCode),
		DirectResponse: true,
		Body:           cloneBytes(body),
		Headers:        cloneHeader(headers),
	}
}

func cloneHeader(src http.Header) http.Header {
	if src == nil {
		return nil
	}
	dst := make(http.Header, len(src))
	for key, values := range src {
		dst[key] = append([]string(nil), values...)
	}
	return dst
}

func cloneByteSlices(src [][]byte) [][]byte {
	if len(src) == 0 {
		return nil
	}
	dst := make([][]byte, 0, len(src))
	for _, item := range src {
		dst = append(dst, cloneBytes(item))
	}
	return dst
}

func nextStreamChunk(ctx context.Context, pending *[]coreexecutor.StreamChunk, closed *bool, chunks <-chan coreexecutor.StreamChunk) (coreexecutor.StreamChunk, bool, bool) {
	if pending != nil && len(*pending) > 0 {
		chunk := (*pending)[0]
		(*pending)[0] = coreexecutor.StreamChunk{}
		*pending = (*pending)[1:]
		return chunk, true, false
	}
	if closed != nil && *closed {
		return coreexecutor.StreamChunk{}, false, false
	}
	var chunk coreexecutor.StreamChunk
	var ok bool
	if ctx != nil {
		select {
		case <-ctx.Done():
			return coreexecutor.StreamChunk{}, false, true
		case chunk, ok = <-chunks:
			// A channel closed together with the cancellation was cut by it: the select above picks at random when both are
			// ready, and the plain close would be reported as a success.
			if !ok && ctx.Err() != nil {
				return coreexecutor.StreamChunk{}, false, true
			}
		}
	} else {
		chunk, ok = <-chunks
	}
	if !ok && closed != nil {
		*closed = true
	}
	return chunk, ok, false
}

func appendStreamInterceptorHistory(history [][]byte, chunk []byte) [][]byte {
	if len(chunk) == 0 {
		return history
	}
	history = append(history, cloneBytes(chunk))
	for len(history) > maxStreamInterceptorHistoryChunks || byteSlicesSize(history) > maxStreamInterceptorHistoryBytes {
		history[0] = nil
		history = history[1:]
	}
	if len(history) == 0 {
		return nil
	}
	return history
}

func byteSlicesSize(items [][]byte) int {
	total := 0
	for _, item := range items {
		total += len(item)
	}
	return total
}

func finalInterceptorHeaders(current, intercepted http.Header) http.Header {
	if intercepted == nil {
		return current
	}
	if len(intercepted) == 0 {
		return nil
	}
	return cloneHeader(intercepted)
}

func downstreamHeadersFromExecutor(headers http.Header, passthrough bool) http.Header {
	if !passthrough {
		return nil
	}
	return FilterUpstreamHeaders(headers)
}

func downstreamHeadersAfterInterceptors(baseRaw, finalRaw http.Header, passthrough bool) http.Header {
	if passthrough {
		return FilterUpstreamHeaders(finalRaw)
	}
	return FilterUpstreamHeaders(diffHeaders(baseRaw, finalRaw))
}

func diffHeaders(base, next http.Header) http.Header {
	if len(next) == 0 {
		return nil
	}
	baseValues := make(map[string][]string, len(base))
	for key, values := range base {
		baseValues[http.CanonicalHeaderKey(key)] = values
	}
	out := make(http.Header)
	for key, values := range next {
		canonicalKey := http.CanonicalHeaderKey(key)
		if stringSlicesEqual(baseValues[canonicalKey], values) {
			continue
		}
		out[canonicalKey] = append([]string(nil), values...)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func stringSlicesEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func (h *BaseAPIHandler) interceptorHost() PluginInterceptorHost {
	if h == nil {
		return nil
	}
	h.runtimeMu.RLock()
	host := h.PluginHost
	h.runtimeMu.RUnlock()
	if isNilPluginInterceptorHost(host) {
		return nil
	}
	return host
}

func responseInterceptorsEnabled(host PluginInterceptorHost, skipPluginID string) bool {
	if host == nil {
		return false
	}
	if effectiveSkip := effectiveResponseSkipPluginID(host, skipPluginID); effectiveSkip != "" {
		if detector, ok := host.(responseInterceptorSkipDetector); ok {
			return detector.HasResponseInterceptorsExcept(effectiveSkip)
		}
	}
	if detector, ok := host.(responseInterceptorDetector); ok {
		return detector.HasResponseInterceptors()
	}
	if detector, ok := host.(responseInterceptorSkipDetector); ok {
		return detector.HasResponseInterceptorsExcept("")
	}
	return true
}

func streamInterceptorsEnabled(host PluginInterceptorHost, skipPluginID string) bool {
	if host == nil {
		return false
	}
	if effectiveSkip := effectiveStreamSkipPluginID(host, skipPluginID); effectiveSkip != "" {
		if detector, ok := host.(streamInterceptorSkipDetector); ok {
			return detector.HasStreamInterceptorsExcept(effectiveSkip)
		}
	}
	if detector, ok := host.(streamInterceptorDetector); ok {
		return detector.HasStreamInterceptors()
	}
	if detector, ok := host.(streamInterceptorSkipDetector); ok {
		return detector.HasStreamInterceptorsExcept("")
	}
	return true
}

func requestInterceptorsEnabled(host PluginInterceptorHost) bool {
	if host == nil {
		return false
	}
	if detector, ok := host.(requestInterceptorDetector); ok {
		return detector.HasRequestInterceptors()
	}
	return true
}

type requestAfterAuthCapture struct {
	mu                      sync.Mutex
	set                     bool
	headers                 http.Header
	body                    []byte
	originalRequest         []byte
	originalRequestReplaced bool
	path                    string
}

func (c *requestAfterAuthCapture) record(req coreexecutor.RequestAfterAuthInterceptRequest, resp coreexecutor.RequestAfterAuthInterceptResponse) {
	if c == nil {
		return
	}
	headers := mergeRequestInterceptorHeaders(req.Headers, resp.Headers, resp.ClearHeaders)
	var body []byte
	var originalRequest []byte
	originalRequestReplaced := false
	if len(resp.Body) > 0 {
		body = resp.Body
		originalRequest = resp.Body
		originalRequestReplaced = true
	}
	path := strings.TrimSpace(resp.Path)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.set = true
	c.headers = headers
	c.body = body
	c.originalRequest = originalRequest
	c.originalRequestReplaced = originalRequestReplaced
	c.path = path
}

func (c *requestAfterAuthCapture) apply(req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Request, coreexecutor.Options) {
	if c == nil {
		return req, opts
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.set {
		return req, opts
	}
	if c.originalRequestReplaced {
		req.Payload = c.body
		opts.OriginalRequest = c.originalRequest
	}
	opts.Headers = cloneHeader(c.headers)
	if c.path != "" {
		if opts.Metadata == nil {
			opts.Metadata = make(map[string]any, 1)
		} else {
			opts.Metadata = maps.Clone(opts.Metadata)
		}
		opts.Metadata[coreexecutor.RequestPathMetadataKey] = c.path
	}
	return req, opts
}

func mergeRequestInterceptorHeaders(current, updates http.Header, clear []string) http.Header {
	if updates == nil && len(clear) == 0 {
		return cloneHeader(current)
	}
	out := cloneHeader(current)
	if out == nil && (len(updates) > 0 || len(clear) > 0) {
		out = make(http.Header)
	}
	for _, key := range clear {
		out.Del(key)
	}
	for key, values := range updates {
		out.Del(key)
		for _, value := range values {
			out.Add(key, value)
		}
	}
	return out
}

func interceptRequestBeforeAuth(ctx context.Context, host PluginInterceptorHost, req pluginapi.RequestInterceptRequest, skipPluginID string) pluginapi.RequestInterceptResponse {
	if skipPluginID != "" {
		if skipper, ok := host.(pluginInterceptorSkipHost); ok {
			return skipper.InterceptRequestBeforeAuthExcept(ctx, req, skipPluginID)
		}
	}
	return host.InterceptRequestBeforeAuth(ctx, req)
}

func interceptRequestAfterAuth(ctx context.Context, host PluginInterceptorHost, req pluginapi.RequestInterceptRequest, skipPluginID string) pluginapi.RequestInterceptResponse {
	if skipPluginID != "" {
		if skipper, ok := host.(pluginInterceptorSkipHost); ok {
			return skipper.InterceptRequestAfterAuthExcept(ctx, req, skipPluginID)
		}
	}
	return host.InterceptRequestAfterAuth(ctx, req)
}

func interceptResponse(ctx context.Context, host PluginInterceptorHost, req pluginapi.ResponseInterceptRequest, skipPluginID string) pluginapi.ResponseInterceptResponse {
	if skipID := strings.TrimSpace(skipPluginID); skipID != "" {
		if skipper, ok := host.(responseInterceptorSkipHost); ok {
			return skipper.InterceptResponseExcept(ctx, req, skipID)
		}
	}
	return host.InterceptResponse(ctx, req)
}

func interceptStreamChunk(ctx context.Context, host PluginInterceptorHost, req pluginapi.StreamChunkInterceptRequest, skipPluginID string) pluginapi.StreamChunkInterceptResponse {
	if skipID := strings.TrimSpace(skipPluginID); skipID != "" {
		if skipper, ok := host.(streamChunkInterceptorSkipHost); ok {
			return skipper.InterceptStreamChunkExcept(ctx, req, skipID)
		}
	}
	return host.InterceptStreamChunk(ctx, req)
}

func (h *BaseAPIHandler) applyRequestInterceptorsBeforeAuth(ctx context.Context, handlerType, requestedModel, requestID string, req coreexecutor.Request, opts coreexecutor.Options, skipPluginID string) (coreexecutor.Request, coreexecutor.Options, *interfaces.ErrorMessage) {
	host := h.interceptorHost()
	if !requestInterceptorsEnabled(host) {
		return req, opts, nil
	}
	resp := interceptRequestBeforeAuth(ctx, host, pluginapi.RequestInterceptRequest{
		RequestID:      requestID,
		TraceID:        logging.GetRequestID(ctx),
		SourceFormat:   handlerType,
		Model:          req.Model,
		RequestedModel: requestedModel,
		Stream:         opts.Stream,
		Headers:        cloneHeader(opts.Headers),
		Body:           req.Payload,
		CallerScope:    callerScopeFromMetadata(opts.Metadata),
		Metadata:       opts.Metadata,
	}, skipPluginID)
	opts.Headers = finalInterceptorHeaders(opts.Headers, resp.Headers)
	if len(resp.Body) > 0 {
		req.Payload = resp.Body
		opts.OriginalRequest = resp.Body
	}
	if strings.TrimSpace(resp.Path) != "" {
		if opts.Metadata == nil {
			opts.Metadata = make(map[string]any, 1)
		} else {
			opts.Metadata = maps.Clone(opts.Metadata)
		}
		opts.Metadata[coreexecutor.RequestPathMetadataKey] = strings.TrimSpace(resp.Path)
	}
	if resp.Terminate {
		return req, opts, requestTerminationError(resp)
	}
	return req, opts, nil
}

func (h *BaseAPIHandler) requestBeforeAuthInterceptor(requestID, skipPluginID string) coreexecutor.RequestBeforeAuthInterceptor {
	if !requestInterceptorsEnabled(h.interceptorHost()) {
		return nil
	}
	return func(ctx context.Context, req coreexecutor.RequestAfterAuthInterceptRequest) coreexecutor.RequestAfterAuthInterceptResponse {
		host := h.interceptorHost()
		if !requestInterceptorsEnabled(host) {
			return coreexecutor.RequestAfterAuthInterceptResponse{}
		}
		resp := interceptRequestBeforeAuth(ctx, host, pluginapi.RequestInterceptRequest{
			RequestID:      requestID,
			TraceID:        logging.GetRequestID(ctx),
			SourceFormat:   req.SourceFormat.String(),
			ToFormat:       "",
			Model:          req.Model,
			RequestedModel: req.RequestedModel,
			Stream:         req.Stream,
			Headers:        cloneHeader(req.Headers),
			Body:           req.Body,
			CallerScope:    callerScopeFromMetadata(req.Metadata),
			Metadata:       req.Metadata,
		}, skipPluginID)
		return coreexecutor.RequestAfterAuthInterceptResponse{
			Path:            strings.TrimSpace(resp.Path),
			Headers:         resp.Headers,
			Body:            resp.Body,
			ClearHeaders:    resp.ClearHeaders,
			Terminate:       resp.Terminate,
			StatusCode:      normalizedTerminationStatus(resp.StatusCode),
			ResponseHeaders: resp.ResponseHeaders,
			ResponseBody:    resp.ResponseBody,
		}
	}
}

func (h *BaseAPIHandler) requestAfterAuthInterceptor(capture *requestAfterAuthCapture, requestID, skipPluginID string) coreexecutor.RequestAfterAuthInterceptor {
	if !requestInterceptorsEnabled(h.interceptorHost()) {
		return nil
	}
	return func(ctx context.Context, req coreexecutor.RequestAfterAuthInterceptRequest) coreexecutor.RequestAfterAuthInterceptResponse {
		resp := h.applyRequestInterceptorsAfterAuth(ctx, req, requestID, skipPluginID)
		if capture != nil && !resp.Terminate {
			capture.record(req, resp)
		}
		return resp
	}
}

func (h *BaseAPIHandler) webSocketResponseObserver(requestID, skipPluginID string) coreexecutor.WebSocketResponseObserver {
	host := h.interceptorHost()
	if !webSocketResponseObserversEnabled(host) {
		return nil
	}
	observerHost, ok := host.(webSocketResponseObserverHost)
	if !ok {
		return nil
	}
	skipHost, _ := host.(webSocketResponseObserverSkipHost)
	return func(ctx context.Context, ev coreexecutor.WebSocketResponseEvent) {
		traceID := ev.TraceID
		if traceID == "" {
			traceID = logging.GetRequestID(ctx)
		}
		reqID := ev.RequestID
		if reqID == "" {
			reqID = requestID
		}
		pluginEvent := pluginapi.WebSocketResponseEvent{
			RequestID:      reqID,
			TraceID:        traceID,
			SourceFormat:   ev.SourceFormat,
			Model:          ev.Model,
			RequestedModel: ev.RequestedModel,
			Provider:       ev.Provider,
			AuthID:         ev.AuthID,
			AuthLabel:      ev.AuthLabel,
			AuthType:       ev.AuthType,
			AccountID:      ev.AccountID,
			EventType:      ev.EventType,
			Payload:        ev.Payload,
			Metadata:       ev.Metadata,
		}
		if skipPluginID != "" && skipHost != nil {
			skipHost.ObserveWebSocketResponseEventExcept(ctx, pluginEvent, skipPluginID)
			return
		}
		observerHost.ObserveWebSocketResponseEvent(ctx, pluginEvent)
	}
}

func (h *BaseAPIHandler) compactionHooks(requestID, requestedModel, skipPluginID string) *coreexecutor.CompactionHooks {
	host := h.interceptorHost()
	if !compactionProvidersEnabled(host, skipPluginID) {
		return nil
	}
	providerHost, ok := host.(compactionProviderHost)
	if !ok || providerHost == nil {
		return nil
	}
	skipHost, _ := host.(compactionProviderSkipHost)
	skipPluginID = strings.TrimSpace(skipPluginID)
	if skipPluginID != "" && skipHost == nil {
		return nil
	}
	return &coreexecutor.CompactionHooks{
		Compact: func(ctx context.Context, req coreexecutor.CompactionHookRequest) coreexecutor.CompactionHookResponse {
			reqModel := strings.TrimSpace(req.RequestedModel)
			if reqModel == "" {
				reqModel = requestedModel
			}
			pluginReq := pluginapi.CompactionRequest{
				RequestID:            requestID,
				TraceID:              logging.GetRequestID(ctx),
				Provider:             req.Provider,
				Model:                req.Model,
				BaseModel:            req.BaseModel,
				RequestedModel:       reqModel,
				SourceFormat:         req.SourceFormat,
				Alt:                  req.Alt,
				Stream:               req.Stream,
				Headers:              cloneHeader(req.Headers),
				Body:                 cloneBytes(req.Body),
				DefaultSummaryPrompt: req.DefaultSummaryPrompt,
				CallerScope:          callerScopeFromMetadata(req.Metadata),
				Metadata:             req.Metadata,
			}
			hookCtx := withoutOuterTurnState(coreexecutor.WithoutWebsocketTransport(ctx))
			callCtx, nestedTracker, candidateResult := withCompactionNestedExecutionTracking(hookCtx)
			var (
				resp pluginapi.CompactionResponse
				ok   bool
			)
			if skipPluginID != "" {
				resp, ok = skipHost.CompactExcept(callCtx, pluginReq, skipPluginID)
			} else {
				resp, ok = providerHost.Compact(callCtx, pluginReq)
			}
			if !ok || !resp.Handled {
				return coreexecutor.CompactionHookResponse{}
			}
			out := coreexecutor.CompactionHookResponse{
				Handled:          true,
				SummaryPrompt:    resp.SummaryPrompt,
				SummaryBody:      cloneBytes(resp.SummaryBody),
				Summary:          resp.Summary,
				EncryptedContent: resp.EncryptedContent,
				ItemID:           resp.ItemID,
				ResponseID:       resp.ResponseID,
				Headers:          cloneHeader(resp.Headers),
				Reject:           resp.Reject,
				RejectStatusCode: resp.RejectStatusCode,
				RejectMessage:    resp.RejectMessage,
				NestedExecution:  candidateResult.nestedExecution(nestedTracker),
			}
			if resp.Usage != nil {
				out.Usage = &coreexecutor.CompactionUsage{
					InputTokens:     resp.Usage.InputTokens,
					OutputTokens:    resp.Usage.OutputTokens,
					TotalTokens:     resp.Usage.TotalTokens,
					CachedTokens:    resp.Usage.CachedTokens,
					ReasoningTokens: resp.Usage.ReasoningTokens,
				}
			}
			return out
		},
		Seal: func(ctx context.Context, req coreexecutor.CompactionSealHookRequest) coreexecutor.CompactionSealHookResponse {
			reqModel := strings.TrimSpace(req.RequestedModel)
			if reqModel == "" {
				reqModel = requestedModel
			}
			pluginReq := pluginapi.CompactionSealRequest{
				RequestID:      requestID,
				TraceID:        logging.GetRequestID(ctx),
				Provider:       req.Provider,
				Model:          req.Model,
				BaseModel:      req.BaseModel,
				RequestedModel: reqModel,
				Summary:        req.Summary,
				CallerScope:    callerScopeFromMetadata(req.Metadata),
				Metadata:       req.Metadata,
			}
			hookCtx := withoutOuterTurnState(coreexecutor.WithoutWebsocketTransport(ctx))
			var (
				resp pluginapi.CompactionSealResponse
				ok   bool
			)
			if skipPluginID != "" {
				resp, ok = skipHost.SealCompactionExcept(hookCtx, pluginReq, skipPluginID)
			} else {
				resp, ok = providerHost.SealCompaction(hookCtx, pluginReq)
			}
			if !ok || !resp.Handled {
				return coreexecutor.CompactionSealHookResponse{}
			}
			return coreexecutor.CompactionSealHookResponse{
				Handled:          true,
				EncryptedContent: resp.EncryptedContent,
				ItemID:           resp.ItemID,
				ResponseID:       resp.ResponseID,
			}
		},
		Expand: func(ctx context.Context, req coreexecutor.CompactionExpandHookRequest) coreexecutor.CompactionExpandHookResponse {
			reqModel := strings.TrimSpace(req.RequestedModel)
			if reqModel == "" {
				reqModel = requestedModel
			}
			pluginReq := pluginapi.CompactionExpandRequest{
				RequestID:        requestID,
				TraceID:          logging.GetRequestID(ctx),
				Provider:         req.Provider,
				Model:            req.Model,
				BaseModel:        req.BaseModel,
				RequestedModel:   reqModel,
				ItemID:           req.ItemID,
				EncryptedContent: req.EncryptedContent,
				RawItem:          cloneBytes(req.RawItem),
				CallerScope:      callerScopeFromMetadata(req.Metadata),
				Metadata:         req.Metadata,
			}
			hookCtx := withoutOuterTurnState(coreexecutor.WithoutWebsocketTransport(ctx))
			var (
				resp pluginapi.CompactionExpandResponse
				ok   bool
			)
			if skipPluginID != "" {
				resp, ok = skipHost.ExpandCompactionExcept(hookCtx, pluginReq, skipPluginID)
			} else {
				resp, ok = providerHost.ExpandCompaction(hookCtx, pluginReq)
			}
			if !ok || !resp.Handled {
				return coreexecutor.CompactionExpandHookResponse{}
			}
			var items [][]byte
			if len(resp.ReplacementItems) > 0 {
				items = make([][]byte, 0, len(resp.ReplacementItems))
				for _, raw := range resp.ReplacementItems {
					items = append(items, cloneBytes(raw))
				}
			}
			return coreexecutor.CompactionExpandHookResponse{
				Handled:          true,
				Summary:          resp.Summary,
				ReplacementItems: items,
				Reject:           resp.Reject,
				RejectStatusCode: resp.RejectStatusCode,
				RejectMessage:    resp.RejectMessage,
			}
		},
	}
}

func (h *BaseAPIHandler) applyRequestInterceptorsAfterAuth(ctx context.Context, req coreexecutor.RequestAfterAuthInterceptRequest, requestID, skipPluginID string) coreexecutor.RequestAfterAuthInterceptResponse {
	host := h.interceptorHost()
	if !requestInterceptorsEnabled(host) {
		return coreexecutor.RequestAfterAuthInterceptResponse{}
	}
	resp := interceptRequestAfterAuth(ctx, host, pluginapi.RequestInterceptRequest{
		RequestID:      requestID,
		TraceID:        logging.GetRequestID(ctx),
		SourceFormat:   req.SourceFormat.String(),
		ToFormat:       req.ToFormat.String(),
		Model:          req.Model,
		RequestedModel: req.RequestedModel,
		Stream:         req.Stream,
		Headers:        cloneHeader(req.Headers),
		Body:           req.Body,
		CallerScope:    callerScopeFromMetadata(req.Metadata),
		Metadata:       req.Metadata,
	}, skipPluginID)
	return coreexecutor.RequestAfterAuthInterceptResponse{
		Path:            strings.TrimSpace(resp.Path),
		Headers:         resp.Headers,
		Body:            resp.Body,
		ClearHeaders:    resp.ClearHeaders,
		Terminate:       resp.Terminate,
		TerminateScope:  resp.TerminateScope,
		StatusCode:      normalizedTerminationStatus(resp.StatusCode),
		ResponseHeaders: resp.ResponseHeaders,
		ResponseBody:    resp.ResponseBody,
	}
}

func (h *BaseAPIHandler) applyResponseInterceptors(ctx context.Context, kind, requestID, handlerType, normalizedModel, requestedModel string, opts coreexecutor.Options, rawResponseHeaders, responseHeaders http.Header, originalRequest, requestBody, body []byte, statusCode int, skipPluginID string, passthrough bool) ([]byte, http.Header) {
	host := h.interceptorHost()
	if !responseInterceptorsEnabled(host, skipPluginID) {
		return body, responseHeaders
	}
	var reqOriginalRequest []byte
	var reqRequestBody []byte
	if hostIsolatesInterceptorRequestBodies(host) {
		reqOriginalRequest = originalRequest
		reqRequestBody = requestBody
	} else if responseInterceptorIncludesRequestBody(host, skipPluginID) {
		reqOriginalRequest = cloneBytes(originalRequest)
		reqRequestBody = cloneBytes(requestBody)
	}
	resp := interceptResponse(ctx, host, pluginapi.ResponseInterceptRequest{
		Kind:            kind,
		RequestID:       requestID,
		SourceFormat:    handlerType,
		Model:           normalizedModel,
		RequestedModel:  requestedModel,
		Stream:          false,
		RequestHeaders:  cloneHeader(opts.Headers),
		ResponseHeaders: cloneHeader(rawResponseHeaders),
		OriginalRequest: reqOriginalRequest,
		RequestBody:     reqRequestBody,
		Body:            cloneBytes(body),
		StatusCode:      statusCode,
		Metadata:        opts.Metadata,
	}, skipPluginID)
	responseHeaders = downstreamHeadersAfterInterceptors(rawResponseHeaders, finalInterceptorHeaders(rawResponseHeaders, resp.Headers), passthrough)
	if len(resp.Body) > 0 {
		body = cloneBytes(resp.Body)
	}
	return body, responseHeaders
}

// ModelDetailIDContextKey requests selection from the final, plugin-filtered catalog.
const ModelDetailIDContextKey = "cliproxy.model_detail_id"

// Metadata keys carrying downstream caller identity to model-directory interceptors.
const (
	modelListAccessProviderMetadataKey = "access_provider"
	modelListFrontendAuthMetadataKey   = "frontend_auth_metadata"
)

// modelListInterceptorMetadata assembles the caller identity metadata forwarded to model-list
// response interceptors and lifecycle events, mirroring the metadata built for execution paths.
func modelListInterceptorMetadata(c *gin.Context) map[string]any {
	if c == nil {
		return nil
	}
	var meta map[string]any
	setMeta := func(key string, value any) {
		if meta == nil {
			meta = make(map[string]any)
		}
		meta[key] = value
	}
	if callerScope := RequestCallerScope(c); callerScope != "" {
		setMeta(coreexecutor.CallerScopeMetadataKey, callerScope)
	}
	if provider, ok := c.Get("accessProvider"); ok {
		if providerName, isString := provider.(string); isString && strings.TrimSpace(providerName) != "" {
			setMeta(modelListAccessProviderMetadataKey, strings.TrimSpace(providerName))
		}
	}
	if rawMetadata, ok := c.Get("accessMetadata"); ok {
		switch authMetadata := rawMetadata.(type) {
		case map[string]string:
			if len(authMetadata) > 0 {
				setMeta(modelListFrontendAuthMetadataKey, maps.Clone(authMetadata))
			}
		case map[string]any:
			if len(authMetadata) > 0 {
				setMeta(modelListFrontendAuthMetadataKey, maps.Clone(authMetadata))
			}
		}
	}
	return meta
}

// WriteModelListResponse serializes the model-list payload, applies plugin response interceptors
// if a plugin host is configured, and writes the resulting headers and body to the Gin context.
func (h *BaseAPIHandler) WriteModelListResponse(c *gin.Context, sourceFormat string, payload any) {
	if c == nil {
		return
	}
	var body []byte
	switch v := payload.(type) {
	case []byte:
		body = cloneBytes(v)
	default:
		var errMarshal error
		body, errMarshal = json.Marshal(payload)
		if errMarshal != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": errMarshal.Error()})
			return
		}
	}

	rawResponseHeaders := http.Header{
		"Content-Type": []string{"application/json; charset=utf-8"},
	}

	var lifecycle *requestLifecycleTracker
	host := h.interceptorHost()
	if host != nil {
		ctx := context.Background()
		var reqHeaders http.Header
		if c.Request != nil {
			reqHeaders = cloneHeader(c.Request.Header)
			if reqCtx := c.Request.Context(); reqCtx != nil {
				ctx = reqCtx
			}
		}
		metadata := modelListInterceptorMetadata(c)
		lifecycle = h.newRequestLifecycleTracker(ctx, sourceFormat, "", "", false, metadata, "")
		if responseInterceptorsEnabled(host, "") {
			resp := interceptResponse(ctx, host, pluginapi.ResponseInterceptRequest{
				Kind:            pluginapi.ResponseInterceptKindModelList,
				RequestID:       lifecycle.requestID(),
				SourceFormat:    sourceFormat,
				Model:           "",
				RequestedModel:  "",
				Stream:          false,
				RequestHeaders:  reqHeaders,
				ResponseHeaders: cloneHeader(rawResponseHeaders),
				OriginalRequest: nil,
				RequestBody:     nil,
				Body:            cloneBytes(body),
				StatusCode:      http.StatusOK,
				Metadata:        metadata,
			}, "")
			if len(resp.Body) > 0 {
				body = cloneBytes(resp.Body)
			}
			if resp.Headers != nil {
				for key, values := range resp.Headers {
					c.Writer.Header()[key] = append([]string(nil), values...)
				}
			}
		}
	}

	if modelID, detail := c.Get(ModelDetailIDContextKey); detail {
		if id, ok := modelID.(string); ok && sourceFormat == "gemini" {
			modelID = strings.TrimPrefix(id, "models/")
		}
		c.Writer.Header().Del("Content-Length")
		var catalog struct {
			Data   []json.RawMessage `json:"data"`
			Models []json.RawMessage `json:"models"`
		}
		if errUnmarshal := json.Unmarshal(body, &catalog); errUnmarshal != nil {
			lifecycle.complete(pluginapi.RequestCompletionFailed, http.StatusBadGateway, errUnmarshal)
			c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": "Invalid model catalog", "type": "api_error"}})
			return
		}
		var selected json.RawMessage
		for _, model := range append(catalog.Data, catalog.Models...) {
			var entry struct {
				ID   string `json:"id"`
				Slug string `json:"slug"`
				Name string `json:"name"`
			}
			if errUnmarshal := json.Unmarshal(model, &entry); errUnmarshal != nil {
				continue
			}
			if entry.ID == "" {
				entry.ID = entry.Slug
			}
			if sourceFormat == "gemini" {
				entry.ID = strings.TrimPrefix(entry.Name, "models/")
			}
			if entry.ID != "" && entry.ID == modelID {
				selected = model
				break
			}
		}
		if selected == nil {
			lifecycle.complete(pluginapi.RequestCompletionFailed, http.StatusNotFound, nil)
			if sourceFormat == "gemini" {
				c.JSON(http.StatusNotFound, ErrorResponse{Error: ErrorDetail{Message: "Not Found", Type: "not_found"}})
				return
			}
			c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"message": "Model not found", "type": "invalid_request_error", "code": "model_not_found"}})
			return
		}
		body = selected
	}
	lifecycle.complete(pluginapi.RequestCompletionSucceeded, http.StatusOK, nil)
	if c.Writer.Header().Get("Content-Type") == "" {
		c.Header("Content-Type", "application/json; charset=utf-8")
	}
	c.Set("API_RESPONSE", cloneBytes(body))
	c.Status(http.StatusOK)
	_, _ = c.Writer.Write(body)
}

// Package handlers provides core API handler functionality for the CLI Proxy API server.
// It includes common types, client management, load balancing, and error handling
// shared across all API endpoint handlers (OpenAI, Claude, Gemini).
package handlers

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coresession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	"golang.org/x/net/context"
)

// ErrorResponse represents a standard error response format for the API.
// It contains a single ErrorDetail field.
type ErrorResponse struct {
	// Error contains detailed information about the error that occurred.
	Error ErrorDetail `json:"error"`
}

// ErrorDetail provides specific information about an error that occurred.
// It includes a human-readable message, an error type, and an optional error code.
type ErrorDetail struct {
	// Message is a human-readable message providing more details about the error.
	Message string `json:"message"`

	// Type is the category of error that occurred (e.g., "invalid_request_error").
	Type string `json:"type"`

	// Code is a short code identifying the error, if applicable.
	Code string `json:"code,omitempty"`

	// AppealURL optionally carries an operator-facing appeal URL for terminal account suspensions.
	AppealURL string `json:"appeal_url,omitempty"`

	// Retryable optionally indicates whether a retry might fix the issue automatically.
	Retryable *bool `json:"retryable,omitempty"`
}

const idempotencyKeyMetadataKey = "idempotency_key"

const (
	defaultStreamingKeepAliveSeconds   = 0
	defaultStreamingBootstrapRetries   = 0
	defaultContinuityKeepAliveInterval = 10 * time.Second
	// Stream interceptor history is intentionally bounded and not configurable in the first SDK surface.
	maxStreamInterceptorHistoryChunks = 64
	maxStreamInterceptorHistoryBytes  = 1 << 20
)

// BuildErrorResponseBody builds an OpenAI-compatible JSON error response body.
// If errText is already valid JSON, it is compacted to ensure single-line SSE compatibility
// while preserving upstream error payloads.
func BuildErrorResponseBody(status int, errText string) []byte {
	return BuildErrorResponseBodyWithError(status, errText, nil)
}

// BuildErrorResponseBodyWithError builds an OpenAI-compatible JSON error response body,
// preserving structured classifications (such as terminal upstream auth failures and retryable flags)
// present in err.
func BuildErrorResponseBodyWithError(status int, errText string, err error) []byte {
	return buildErrorResponseBodyWithError(status, errText, err, false)
}

func extractJSONErrorMessage(raw string) string {
	if msg := strings.TrimSpace(ojson.Get(raw, "error.message").String()); msg != "" {
		return msg
	}
	if msg := strings.TrimSpace(ojson.Get(raw, "message").String()); msg != "" {
		return msg
	}
	return ""
}

func buildErrorResponseBodyWithError(status int, errText string, err error, forceRebuildJSON bool) []byte {
	if status <= 0 {
		status = http.StatusInternalServerError
	}
	if strings.TrimSpace(errText) == "" {
		errText = http.StatusText(status)
		if errText == "" {
			errText = fmt.Sprintf("HTTP %d", status)
		}
	}

	trimmed := strings.TrimSpace(errText)

	if coreauth.IsTerminalAuthError(err) {
		message := errText
		if trimmed != "" && json.Valid([]byte(trimmed)) {
			if extracted := extractJSONErrorMessage(trimmed); extracted != "" {
				message = extracted
			}
		}
		r := false
		payload, errMarshal := json.Marshal(ErrorResponse{
			Error: ErrorDetail{
				Message:   message,
				Type:      "authentication_error",
				Code:      "upstream_authentication_required",
				Retryable: &r,
			},
		})
		if errMarshal != nil {
			return []byte(fmt.Sprintf(`{"error":{"message":%q,"type":"authentication_error","code":"upstream_authentication_required","retryable":false}}`, message))
		}
		return payload
	}

	if trimmed != "" && json.Valid([]byte(trimmed)) {
		if !forceRebuildJSON {
			var compact bytes.Buffer
			if errCompact := json.Compact(&compact, []byte(trimmed)); errCompact == nil {
				return compact.Bytes()
			}
			return []byte(trimmed)
		}
		if extracted := extractJSONErrorMessage(trimmed); extracted != "" {
			errText = extracted
		} else if err != nil {
			if fallback := strings.TrimSpace(err.Error()); fallback != "" && !json.Valid([]byte(fallback)) {
				errText = fallback
			} else if statusText := http.StatusText(status); statusText != "" {
				errText = statusText
			} else {
				errText = fmt.Sprintf("HTTP %d", status)
			}
		} else if statusText := http.StatusText(status); statusText != "" {
			errText = statusText
		} else {
			errText = fmt.Sprintf("HTTP %d", status)
		}
	}

	if coreauth.IsTOSViolationError(err) {
		message := util.RedactCredentialSecrets(errText)
		appealURL, _ := coreauth.TOSAppealMetadata(err)
		appealURL = strings.TrimSpace(util.RedactCredentialSecrets(appealURL))
		if appealURL != "" && !strings.Contains(message, appealURL) {
			message = message + " (appeal: " + appealURL + ")"
		}
		r := false
		payload, errMarshal := json.Marshal(ErrorResponse{
			Error: ErrorDetail{
				Message:   message,
				Type:      "permission_error",
				Code:      "tos_violation",
				AppealURL: appealURL,
				Retryable: &r,
			},
		})
		if errMarshal != nil {
			return []byte(fmt.Sprintf(`{"error":{"message":%q,"type":"permission_error","code":"tos_violation","retryable":false}}`, message))
		}
		return payload
	}

	var authErr *coreauth.Error
	if errors.As(err, &authErr) && authErr != nil && strings.EqualFold(strings.TrimSpace(authErr.Code), "session_auth_unavailable") {
		r := authErr.Retryable
		payload, errMarshal := json.Marshal(ErrorResponse{
			Error: ErrorDetail{
				Message:   errText,
				Type:      "server_error",
				Code:      "session_auth_unavailable",
				Retryable: &r,
			},
		})
		if errMarshal != nil {
			return []byte(fmt.Sprintf(`{"error":{"message":%q,"type":"server_error","code":"session_auth_unavailable","retryable":%t}}`, errText, r))
		}
		return payload
	}

	errType := "invalid_request_error"
	var code string
	switch status {
	case http.StatusUnauthorized:
		errType = "authentication_error"
		code = "invalid_api_key"
	case http.StatusForbidden:
		errType = "permission_error"
		if clienterror.IsDevinContentPolicyError(status, err) || clienterror.IsDevinContentPolicyText(errText) ||
			clienterror.IsCloudflareSignatureBlock(status, err) || clienterror.IsCloudflareSignatureBlockText(errText) ||
			(authErr != nil && clienterror.IsCloudflareSignatureBlockText(authErr.Message)) {
			code = "unauthorized_client"
		} else {
			code = "insufficient_quota"
		}
	case http.StatusTooManyRequests:
		errType = "rate_limit_error"
		code = "rate_limit_exceeded"
	case http.StatusNotFound:
		errType = "invalid_request_error"
		code = "model_not_found"
	case http.StatusRequestTimeout:
		errType = "server_error"
		code = "request_timeout"
	default:
		if status >= http.StatusInternalServerError {
			errType = "server_error"
			code = "internal_server_error"
		}
	}

	payload, errMarshal := json.Marshal(ErrorResponse{
		Error: ErrorDetail{
			Message: errText,
			Type:    errType,
			Code:    code,
		},
	})
	if errMarshal != nil {
		return []byte(fmt.Sprintf(`{"error":{"message":%q,"type":"server_error","code":"internal_server_error"}}`, errText))
	}
	return payload
}

var streamingKeepAliveTickerFactory func(interval time.Duration) (<-chan time.Time, func())
var streamingKeepAliveTickerWithResetFactory func(interval time.Duration) (<-chan time.Time, func(), func())
var continuityKeepAliveTickerFactory func(interval time.Duration) (<-chan time.Time, func())
var continuityKeepAliveIntervalOverride time.Duration

func defaultStreamingKeepAliveTickerWithReset(interval time.Duration) (<-chan time.Time, func(), func()) {
	ticker := time.NewTicker(interval)
	reset := func() {
		ticker.Reset(interval)
		select {
		case <-ticker.C:
		default:
		}
	}
	return ticker.C, ticker.Stop, reset
}

// StreamingKeepAliveInterval returns the streaming keep-alive interval for this server (SSE heartbeats and WebSocket Ping frames).
// Returning 0 disables keep-alives (default when unset).
func StreamingKeepAliveInterval(cfg *config.SDKConfig) time.Duration {
	seconds := defaultStreamingKeepAliveSeconds
	if cfg != nil {
		seconds = cfg.Streaming.KeepAliveSeconds
	}
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// StreamingSendKeepAliveBeforeFT returns whether SSE keep-alives should be sent before the first token arrives.
// It is active only when streaming.send-keepalive-before-ft is true and streaming.keepalive-seconds > 0.
func StreamingSendKeepAliveBeforeFT(cfg *config.SDKConfig) bool {
	return cfg != nil && cfg.Streaming.SendKeepAliveBeforeFT && StreamingKeepAliveInterval(cfg) > 0
}

// NewStreamingKeepAliveTickerWithReset returns a ticker channel, a stop function, and a reset function
// for streaming keep-alives. When interval <= 0, it returns a nil channel and no-op functions.
func NewStreamingKeepAliveTickerWithReset(interval time.Duration) (<-chan time.Time, func(), func()) {
	if interval <= 0 {
		return nil, func() {}, func() {}
	}
	if streamingKeepAliveTickerWithResetFactory != nil {
		return streamingKeepAliveTickerWithResetFactory(interval)
	}
	if streamingKeepAliveTickerFactory != nil {
		keepAliveC, stop := streamingKeepAliveTickerFactory(interval)
		return keepAliveC, stop, func() {}
	}
	return defaultStreamingKeepAliveTickerWithReset(interval)
}

// NewStreamingKeepAliveTicker returns a ticker channel and a stop function for streaming keep-alives.
// When interval <= 0, it returns a nil channel and a no-op stop function.
func NewStreamingKeepAliveTicker(interval time.Duration) (<-chan time.Time, func()) {
	keepAliveC, stop, _ := NewStreamingKeepAliveTickerWithReset(interval)
	return keepAliveC, stop
}

// NewPreFirstTokenKeepAliveTicker returns a ticker channel and a stop function for pre-first-token SSE keep-alives.
// It is active only when streaming.send-keepalive-before-ft is true and streaming.keepalive-seconds > 0.
func NewPreFirstTokenKeepAliveTicker(cfg *config.SDKConfig) (<-chan time.Time, func()) {
	if !StreamingSendKeepAliveBeforeFT(cfg) {
		return nil, func() {}
	}
	return NewStreamingKeepAliveTicker(StreamingKeepAliveInterval(cfg))
}

// ContinuityKeepAliveInterval returns the keep-alive interval used only while a
// bounded scheduler continuity wait is active.
func ContinuityKeepAliveInterval(cfg *config.SDKConfig) time.Duration {
	if continuityKeepAliveIntervalOverride > 0 {
		return continuityKeepAliveIntervalOverride
	}
	if interval := StreamingKeepAliveInterval(cfg); interval > 0 {
		return interval
	}
	return defaultContinuityKeepAliveInterval
}

// NewContinuityKeepAliveTicker returns a ticker channel and stop function for wait-only continuity keep-alives.
func NewContinuityKeepAliveTicker(cfg *config.SDKConfig) (<-chan time.Time, func()) {
	interval := ContinuityKeepAliveInterval(cfg)
	if interval <= 0 {
		return nil, func() {}
	}
	if continuityKeepAliveTickerFactory != nil {
		return continuityKeepAliveTickerFactory(interval)
	}
	return NewStreamingKeepAliveTicker(interval)
}

// SetContinuityKeepAliveTickerFactoryForTest overrides the wait-only continuity ticker factory for tests.
func SetContinuityKeepAliveTickerFactoryForTest(factory func(interval time.Duration) (<-chan time.Time, func())) func() {
	prev := continuityKeepAliveTickerFactory
	continuityKeepAliveTickerFactory = factory
	return func() {
		continuityKeepAliveTickerFactory = prev
	}
}

// SetContinuityKeepAliveIntervalForTest overrides the continuity wait keep-alive interval for tests.
func SetContinuityKeepAliveIntervalForTest(interval time.Duration) func() {
	prev := continuityKeepAliveIntervalOverride
	continuityKeepAliveIntervalOverride = interval
	return func() {
		continuityKeepAliveIntervalOverride = prev
	}
}

// SetStreamingKeepAliveTickerFactoryForTest overrides the keep-alive ticker factory for deterministic tests
// and returns a restore function.
func SetStreamingKeepAliveTickerFactoryForTest(factory func(interval time.Duration) (<-chan time.Time, func())) func() {
	prev := streamingKeepAliveTickerFactory
	if factory != nil {
		streamingKeepAliveTickerFactory = factory
	}
	return func() {
		streamingKeepAliveTickerFactory = prev
	}
}

// SetStreamingKeepAliveTickerWithResetFactoryForTest overrides the keep-alive ticker-with-reset factory
// for deterministic tests and returns a restore function.
func SetStreamingKeepAliveTickerWithResetFactoryForTest(factory func(interval time.Duration) (<-chan time.Time, func(), func())) func() {
	prev := streamingKeepAliveTickerWithResetFactory
	if factory != nil {
		streamingKeepAliveTickerWithResetFactory = factory
	}
	return func() {
		streamingKeepAliveTickerWithResetFactory = prev
	}
}

// NonStreamingKeepAliveInterval returns the keep-alive interval for non-streaming responses.
// Returning 0 disables keep-alives (default when unset).
func NonStreamingKeepAliveInterval(cfg *config.SDKConfig) time.Duration {
	seconds := 0
	if cfg != nil {
		seconds = cfg.NonStreamKeepAliveInterval
	}
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// StreamingBootstrapRetries returns how many times a streaming request may be retried before any bytes are sent.
func StreamingBootstrapRetries(cfg *config.SDKConfig) int {
	retries := defaultStreamingBootstrapRetries
	if cfg != nil {
		retries = cfg.Streaming.BootstrapRetries
	}
	if retries < 0 {
		retries = 0
	}
	return retries
}

// PassthroughHeadersEnabled returns whether upstream response headers should be forwarded to clients.
// Default is false.
func PassthroughHeadersEnabled(cfg *config.SDKConfig) bool {
	return cfg != nil && cfg.PassthroughHeaders
}

// executionPassthroughHeaders keeps client responses behind passthrough-headers while
// plugin-host internal executions always receive filtered upstream headers.
func executionPassthroughHeaders(cfg *config.SDKConfig, internal bool) bool {
	return internal || PassthroughHeadersEnabled(cfg)
}

func requestExecutionMetadata(ctx context.Context) map[string]any {
	// Idempotency-Key is an optional client-supplied header used to correlate retries.
	// Only include it if the client explicitly provides it.
	key := ""
	requestPath := ""
	var ginCtx *gin.Context
	if ctx != nil {
		if requestGinCtx, ok := ctx.Value("gin").(*gin.Context); ok && requestGinCtx != nil && requestGinCtx.Request != nil {
			ginCtx = requestGinCtx
			key = strings.TrimSpace(ginCtx.GetHeader("Idempotency-Key"))
			requestPath = strings.TrimSpace(ginCtx.FullPath())
			if requestPath == "" && ginCtx.Request.URL != nil {
				requestPath = strings.TrimSpace(ginCtx.Request.URL.Path)
			}
		}
	}

	meta := make(map[string]any)
	if key != "" {
		meta[idempotencyKeyMetadataKey] = key
	}
	if requestPath != "" {
		meta[coreexecutor.RequestPathMetadataKey] = requestPath
	}
	if pinnedAuthID := pinnedAuthIDFromContext(ctx); pinnedAuthID != "" {
		meta[coreexecutor.PinnedAuthMetadataKey] = pinnedAuthID
	}
	if excludedAuthIDs := excludedAuthIDsFromContext(ctx); len(excludedAuthIDs) > 0 {
		meta[coreexecutor.ExcludedAuthIDsMetadataKey] = excludedAuthIDs
	}
	if selectedCallback := selectedAuthIDCallbackFromContext(ctx); selectedCallback != nil {
		meta[coreexecutor.SelectedAuthCallbackMetadataKey] = selectedCallback
	}
	if finalizedFormatCallback := finalizedResponseFormatCallbackFromContext(ctx); finalizedFormatCallback != nil {
		meta[coreexecutor.FinalizedResponseFormatCallbackMetadataKey] = finalizedFormatCallback
	}
	if ginCtx != nil && !websocket.IsWebSocketUpgrade(ginCtx.Request) {
		if traceCallback := logging.GinCPATraceIDCallback(ginCtx); traceCallback != nil {
			meta[coreexecutor.SelectedAuthIndexCallbackMetadataKey] = traceCallback
		}
	}
	if executionSessionID := executionSessionIDFromContext(ctx); executionSessionID != "" {
		meta[coreexecutor.ExecutionSessionMetadataKey] = executionSessionID
	}
	if callerScope := RequestCallerScope(ginCtx); callerScope != "" {
		meta[coreexecutor.CallerScopeMetadataKey] = callerScope
	}
	if disallowFreeAuthFromContext(ctx) {
		meta[coreexecutor.DisallowFreeAuthMetadataKey] = true
	}
	if requireImageGen, globalDisabledAll := imageGenerationEligibilityFromContext(ctx); requireImageGen {
		meta[coreexecutor.RequireImageGenerationMetadataKey] = true
		if globalDisabledAll {
			meta[coreexecutor.GlobalDisableImageGenerationAllMetadataKey] = true
		}
	}
	return meta
}

func requestClientIP(request *http.Request) string {
	if request == nil {
		return ""
	}
	remoteAddr := strings.TrimSpace(request.RemoteAddr)
	if host, _, errSplit := net.SplitHostPort(remoteAddr); errSplit == nil {
		return strings.TrimSpace(host)
	}
	return remoteAddr
}

func extractSessionIDsFromRequest(request *http.Request) (string, string) {
	if request == nil || request.Header == nil {
		return "", ""
	}
	if info, ok := coresession.ExtractSessionInfo(request.Header, nil, nil); ok {
		return info.SessionID, info.ParentSessionID
	}
	return "", ""
}

// EnrichContextWithSessionHierarchy extracts canonical session and parent session identities
// from headers, payload, and metadata and records them in ClientRequestMetadata.
func EnrichContextWithSessionHierarchy(ctx context.Context, headers http.Header, payload []byte, metadata map[string]any) context.Context {
	meta := logging.GetClientRequestMetadata(ctx)
	if info, ok := coresession.ExtractSessionInfo(headers, payload, metadata); ok {
		meta.SessionID = info.SessionID
		meta.ParentSessionID = info.ParentSessionID
		if meta.SessionID != "" && meta.SessionID == meta.ParentSessionID {
			meta.ParentSessionID = ""
		}
		ctx = logging.WithClientRequestMetadata(ctx, meta)
		return util.WithSessionID(ctx, meta.SessionID)
	}
	if meta.SessionID != "" || meta.ParentSessionID != "" || util.SessionIDFromContext(ctx) != "" {
		meta.SessionID = ""
		meta.ParentSessionID = ""
		ctx = logging.WithClientRequestMetadata(ctx, meta)
		return util.WithSessionID(ctx, "")
	}
	return ctx
}

func enrichContextWithSessionHierarchy(ctx context.Context, headers http.Header, payload []byte, metadata map[string]any) context.Context {
	return EnrichContextWithSessionHierarchy(ctx, headers, payload, metadata)
}

// RequestCallerScope returns the irreversible caller scope derived from the authenticated
// downstream principal stored on ginCtx ("userApiKey"), or empty if unavailable.
func RequestCallerScope(ginCtx *gin.Context) string {
	if ginCtx == nil {
		return ""
	}
	value, exists := ginCtx.Get("userApiKey")
	if !exists || value == nil {
		return ""
	}
	return coresession.CallerScope(fmt.Sprint(value))
}

func addCallerScopeMetadata(meta map[string]any, callerScope string) {
	if meta == nil {
		return
	}
	callerScope = strings.TrimSpace(callerScope)
	if callerScope == "" {
		return
	}
	meta[coreexecutor.CallerScopeMetadataKey] = callerScope
}

func callerScopeFromMetadata(meta map[string]any) string {
	if len(meta) == 0 {
		return ""
	}
	value, ok := meta[coreexecutor.CallerScopeMetadataKey].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

func addAuthSelectionModelMetadata(meta map[string]any, model string) {
	if meta == nil {
		return
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return
	}
	meta[coreexecutor.AuthSelectionModelMetadataKey] = model
}

func setReasoningEffortMetadata(meta map[string]any, handlerType, model string, rawJSON []byte) {
	if meta == nil {
		return
	}
	effort := thinking.ExtractReasoningEffort(rawJSON, handlerType, model)
	if effort == "" {
		return
	}
	meta[coreexecutor.ReasoningEffortMetadataKey] = effort
}

func setServiceTierMetadata(meta map[string]any, rawJSON []byte) {
	if meta == nil {
		return
	}
	serviceTier := coreusage.AutoServiceTier
	node := ojson.GetBytesNoCopy(rawJSON, "service_tier")
	if node.Exists() {
		value := strings.TrimSpace(node.String())
		if value != "" {
			serviceTier = strings.Clone(value)
		}
	}
	meta[coreexecutor.ServiceTierMetadataKey] = serviceTier
}

func setGenerateMetadata(meta map[string]any, rawJSON []byte) {
	if meta == nil {
		return
	}
	// Missing or true means generation is enabled; only an explicit false disables generation.
	generate := true
	node := ojson.GetBytesNoCopy(rawJSON, "generate")
	if node.Exists() && node.IsBool() && !node.Bool() {
		generate = false
	}
	meta[coreexecutor.GenerateMetadataKey] = generate
}

// BaseAPIHandler contains the handlers for API endpoints.
// It holds a pool of clients to interact with the backend service and manages
// load balancing, client selection, and configuration.
type BaseAPIHandler struct {
	runtimeMu sync.RWMutex

	// AuthManager manages auth lifecycle and execution in the new architecture.
	AuthManager *coreauth.Manager

	// Cfg holds the current application configuration.
	Cfg *config.SDKConfig

	// PluginHost optionally applies plugin interceptors around upstream execution.
	PluginHost PluginInterceptorHost

	// ModelRouterHost optionally routes matching requests to a plugin executor, the router's own
	// executor, or a built-in provider before model-to-provider resolution and auth selection.
	ModelRouterHost PluginModelRouterHost
}

// NewBaseAPIHandlers creates a new API handlers instance.
// It takes a slice of clients and configuration as input.
//
// Parameters:
//   - cliClients: A slice of AI service clients
//   - cfg: The application configuration
//
// Returns:
//   - *BaseAPIHandler: A new API handlers instance
func NewBaseAPIHandlers(cfg *config.SDKConfig, authManager *coreauth.Manager) *BaseAPIHandler {
	return &BaseAPIHandler{
		Cfg:         cfg,
		AuthManager: authManager,
	}
}

// UpdateClients updates the handlers' client list and configuration.
// This method is called when the configuration or authentication tokens change.
//
// Parameters:
//   - clients: The new slice of AI service clients
//   - cfg: The new application configuration
func (h *BaseAPIHandler) UpdateClients(cfg *config.SDKConfig) {
	if h == nil {
		return
	}
	h.runtimeMu.Lock()
	h.Cfg = cfg
	h.runtimeMu.Unlock()
}

// HasSchedulerContinuity reports whether the configured auth manager has an active
// plugin scheduler supporting bounded Codex continuity.
func (h *BaseAPIHandler) HasSchedulerContinuity() bool {
	if h == nil || h.AuthManager == nil {
		return false
	}
	return h.AuthManager.HasSchedulerContinuity()
}

// CurrentConfig returns the current application configuration snapshot.
func (h *BaseAPIHandler) CurrentConfig() *config.SDKConfig {
	if h == nil {
		return nil
	}
	h.runtimeMu.RLock()
	cfg := h.Cfg
	h.runtimeMu.RUnlock()
	return cfg
}

// SetPluginHost configures the optional plugin interceptor host.
func (h *BaseAPIHandler) SetPluginHost(host PluginInterceptorHost) {
	if h == nil {
		return
	}
	if isNilPluginInterceptorHost(host) {
		host = nil
	}
	h.runtimeMu.Lock()
	h.PluginHost = host
	h.runtimeMu.Unlock()
}

// SetModelRouterHost configures the optional plugin model router host.
func (h *BaseAPIHandler) SetModelRouterHost(host PluginModelRouterHost) {
	if h == nil {
		return
	}
	if isNilPluginModelRouterHost(host) {
		host = nil
	}
	h.runtimeMu.Lock()
	h.ModelRouterHost = host
	h.runtimeMu.Unlock()
}

// ModelRouterHostSnapshot returns the configured plugin model router host snapshot.
func (h *BaseAPIHandler) ModelRouterHostSnapshot() PluginModelRouterHost {
	if h == nil {
		return nil
	}
	h.runtimeMu.RLock()
	host := h.ModelRouterHost
	h.runtimeMu.RUnlock()
	if isNilPluginModelRouterHost(host) {
		return nil
	}
	return host
}

func isNilPluginInterceptorHost(host PluginInterceptorHost) bool {
	return isNilInterface(host)
}

func isNilPluginModelRouterHost(host PluginModelRouterHost) bool {
	return isNilInterface(host)
}

func isNilInterface(value any) bool {
	if value == nil {
		return true
	}
	// A typed nil pointer stored in an interface is not equal to nil.
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

// GetAlt extracts the 'alt' parameter from the request query string.
// It checks both 'alt' and '$alt' parameters and returns the appropriate value.
//
// Parameters:
//   - c: The Gin context containing the HTTP request
//
// Returns:
//   - string: The alt parameter value, or empty string if it's "sse"
func (h *BaseAPIHandler) GetAlt(c *gin.Context) string {
	var alt string
	var hasAlt bool
	alt, hasAlt = c.GetQuery("alt")
	if !hasAlt {
		alt, _ = c.GetQuery("$alt")
	}
	if alt == "sse" {
		return ""
	}
	return alt
}

// GetContextWithCancel creates a new context with cancellation capabilities.
// It embeds the Gin context and the API handler into the new context for later use.
// The returned cancel function also handles logging the API response if request logging is enabled.
//
// Parameters:
//   - handler: The API handler associated with the request.
//   - c: The Gin context of the current request.
//   - ctx: The parent context (caller values/deadlines are preserved; request context adds cancellation and request ID).
//
// Returns:
//   - context.Context: The new context with cancellation and embedded values.
//   - APIHandlerCancelFunc: A function to cancel the context and log the response.
func (h *BaseAPIHandler) GetContextWithCancel(handler interfaces.APIHandler, c *gin.Context, ctx context.Context) (context.Context, APIHandlerCancelFunc) {
	parentCtx := ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}

	var requestCtx context.Context
	if c != nil && c.Request != nil {
		requestCtx = c.Request.Context()
	}

	if requestCtx != nil {
		parentCtx = httptransport.InheritDecorator(parentCtx, requestCtx)
		parentCtx = logging.InheritDeferredCapture(parentCtx, requestCtx)
	}
	if c != nil && logging.DeferredAPICaptureFromContext(parentCtx) == nil && !logging.DeferredAPIRequestCaptureDisabled(parentCtx) {
		if value, exists := c.Get(logging.DeferredAPIResponseContextKey); exists {
			if capture, ok := value.(*logging.DeferredAPICapture); ok && capture != nil {
				parentCtx = logging.WithDeferredAPICapture(parentCtx, capture)
			}
		}
	}
	if requestCtx != nil && logging.GetRequestID(parentCtx) == "" {
		if requestID := logging.GetRequestID(requestCtx); requestID != "" {
			parentCtx = logging.WithRequestID(parentCtx, requestID)
		} else if requestID = logging.GetGinRequestID(c); requestID != "" {
			parentCtx = logging.WithRequestID(parentCtx, requestID)
		}
	}
	newCtx, cancel := context.WithCancel(parentCtx)

	endpoint := ""
	if c != nil && c.Request != nil {
		path := strings.TrimSpace(c.FullPath())
		if path == "" && c.Request.URL != nil {
			path = strings.TrimSpace(c.Request.URL.Path)
		}
		if path != "" {
			method := strings.TrimSpace(c.Request.Method)
			if method != "" {
				endpoint = method + " " + path
			} else {
				endpoint = path
			}
		}
	}
	if endpoint != "" {
		newCtx = logging.WithEndpoint(newCtx, endpoint)
	}
	if c != nil && c.Request != nil {
		sessionID, parentSessionID := extractSessionIDsFromRequest(c.Request)
		newCtx = logging.WithClientRequestMetadata(newCtx, logging.ClientRequestMetadata{
			ClientIP:         requestClientIP(c.Request),
			ResolvedClientIP: strings.TrimSpace(c.ClientIP()),
			XForwardedFor:    strings.TrimSpace(strings.Join(c.Request.Header.Values("X-Forwarded-For"), ", ")),
			UserAgent:        strings.TrimSpace(c.Request.UserAgent()),
			SessionID:        sessionID,
			ParentSessionID:  parentSessionID,
		})
	}
	newCtx = logging.WithResponseStatusHolder(newCtx)
	newCtx = logging.WithResponseHeadersHolder(newCtx)

	cancelCtx := newCtx
	if requestCtx != nil && requestCtx != parentCtx {
		go func() {
			select {
			case <-requestCtx.Done():
				cancel()
			case <-cancelCtx.Done():
			}
		}()
	}
	newCtx = context.WithValue(newCtx, "gin", c)
	// Detached handlers recover the key and provider from Gin, but only the
	// request context carries the host's explicit native-key verification.
	if _, set := coreusage.IsNativeKeyFromContext(newCtx); !set && !coreusage.HasCapturedIdentity(newCtx) {
		if native, ok := coreusage.IsNativeKeyFromContext(requestCtx); ok {
			newCtx = coreusage.WithIsNativeKey(newCtx, native)
		}
	}
	newCtx = coreusage.CaptureIdentity(newCtx)
	if cfg := h.CurrentConfig(); cfg != nil {
		newCtx = coreauth.WithCodexExtraUserAgents(newCtx, cfg.Client.Codex.ExtraUserAgents)
	}
	newCtx = coreauth.WithCodexClientRequest(newCtx, coreauth.IsCodexClientRequest(newCtx))
	newCtx = context.WithValue(newCtx, "handler", handler)
	return newCtx, func(params ...interface{}) {
		if c != nil {
			logging.SetResponseStatus(cancelCtx, c.Writer.Status())
		}
		if cfg := h.CurrentConfig(); cfg != nil && cfg.RequestLog && len(params) == 1 {
			if captured, exists := c.Get(logging.APIResponseCapturedContextKey); exists {
				if capturedBool, ok := captured.(bool); ok && capturedBool {
					cancel()
					return
				}
			}
			if existing, exists := c.Get("API_RESPONSE"); exists {
				if existingBytes, ok := existing.([]byte); ok && len(bytes.TrimSpace(existingBytes)) > 0 {
					switch params[0].(type) {
					case error, string:
						cancel()
						return
					}
				}
			}

			var payload []byte
			switch data := params[0].(type) {
			case []byte:
				payload = data
			case error:
				if data != nil {
					payload = []byte(data.Error())
				}
			case string:
				payload = []byte(data)
			}
			if len(payload) > 0 {
				if existing, exists := c.Get("API_RESPONSE"); exists {
					if existingBytes, ok := existing.([]byte); ok && len(existingBytes) > 0 {
						trimmedPayload := bytes.TrimSpace(payload)
						if len(trimmedPayload) > 0 && bytes.Contains(existingBytes, trimmedPayload) {
							cancel()
							return
						}
					}
				}
				appendAPIResponse(c, payload)
			}
		}

		cancel()
	}
}

// StartNonStreamingKeepAlive emits blank lines every 5 seconds while waiting for a non-streaming response.
// It returns a stop function that must be called before writing the final response.
func (h *BaseAPIHandler) StartNonStreamingKeepAlive(c *gin.Context, ctx context.Context) func() {
	if h == nil || c == nil {
		return func() {}
	}
	interval := NonStreamingKeepAliveInterval(h.CurrentConfig())
	if interval <= 0 {
		return func() {}
	}
	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		return func() {}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	stopChan := make(chan struct{})
	var stopOnce sync.Once
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopChan:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = c.Writer.Write([]byte("\n"))
				flusher.Flush()
			}
		}
	}()

	return func() {
		stopOnce.Do(func() {
			close(stopChan)
		})
		wg.Wait()
	}
}

// appendAPIResponse records handler fallback data only when executor capture is unavailable.
func appendAPIResponse(c *gin.Context, data []byte) {
	if c == nil || len(data) == 0 {
		return
	}
	// Handler payloads are translated or synthesized; never append them to executor capture.
	if captured, _ := c.Get(logging.APIResponseCapturedContextKey); captured == true {
		return
	}

	// Capture timestamp on first API response
	if _, exists := c.Get("API_RESPONSE_TIMESTAMP"); !exists {
		c.Set("API_RESPONSE_TIMESTAMP", time.Now())
	}

	if existing, exists := c.Get("API_RESPONSE"); exists {
		if existingBytes, ok := existing.([]byte); ok && len(existingBytes) > 0 {
			combined := make([]byte, 0, len(existingBytes)+len(data)+1)
			combined = append(combined, existingBytes...)
			if existingBytes[len(existingBytes)-1] != '\n' {
				combined = append(combined, '\n')
			}
			combined = append(combined, data...)
			c.Set("API_RESPONSE", combined)
			return
		}
	}

	c.Set("API_RESPONSE", bytes.Clone(data))
}

// APIHandlerCancelFunc is a function type for canceling an API handler's context.
// It can optionally accept parameters, which are used for logging the response.
type APIHandlerCancelFunc func(params ...interface{})

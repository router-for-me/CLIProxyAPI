package handlers

import (
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"golang.org/x/net/context"
)

type pinnedAuthContextKey struct{}

type excludedAuthIDsContextKey struct{}

type selectedAuthCallbackContextKey struct{}

type finalizedResponseFormatCallbackContextKey struct{}

type originalRequestContextKey struct{}

type preparedModelRouteContextKey struct{}

type executionSessionContextKey struct{}

type disallowFreeAuthContextKey struct{}

type imageGenerationEligibilityContextKey struct{}

type imageGenerationEligibilityContextValue struct {
	globalDisabledAll bool
}

type nestedExecutionTrackerKey struct{}

type nestedExecutionCandidateResultKey struct{}

type nestedExecutionCandidateResult struct {
	mu            sync.Mutex
	hasPerAttempt bool
	winningCalled bool
}

func (r *nestedExecutionCandidateResult) record(called bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.hasPerAttempt = true
	r.winningCalled = called
	r.mu.Unlock()
}

func (r *nestedExecutionCandidateResult) nestedExecution(fallback *nestedExecutionTracker) bool {
	if r != nil {
		r.mu.Lock()
		hasPerAttempt := r.hasPerAttempt
		winningCalled := r.winningCalled
		r.mu.Unlock()
		if hasPerAttempt {
			return winningCalled
		}
	}
	return fallback.hasNestedExecution()
}

type nestedExecutionTracker struct {
	mu     sync.Mutex
	called bool
	parent *nestedExecutionTracker
}

func (t *nestedExecutionTracker) mark() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.called = true
	parent := t.parent
	t.mu.Unlock()
	if parent != nil {
		parent.mark()
	}
}

func (t *nestedExecutionTracker) hasNestedExecution() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.called
}

func withNestedExecutionTracker(ctx context.Context) (context.Context, *nestedExecutionTracker) {
	if ctx == nil {
		ctx = context.Background()
	}
	if existing, ok := ctx.Value(nestedExecutionTrackerKey{}).(*nestedExecutionTracker); ok && existing != nil {
		return ctx, existing
	}
	tracker := &nestedExecutionTracker{}
	return context.WithValue(ctx, nestedExecutionTrackerKey{}, tracker), tracker
}

func withScopedNestedExecutionTracker(ctx context.Context) (context.Context, *nestedExecutionTracker) {
	if ctx == nil {
		ctx = context.Background()
	}
	parent, _ := ctx.Value(nestedExecutionTrackerKey{}).(*nestedExecutionTracker)
	tracker := &nestedExecutionTracker{parent: parent}
	return context.WithValue(ctx, nestedExecutionTrackerKey{}, tracker), tracker
}

func withCompactionNestedExecutionTracking(ctx context.Context) (context.Context, *nestedExecutionTracker, *nestedExecutionCandidateResult) {
	callCtx, tracker := withScopedNestedExecutionTracker(ctx)
	result := &nestedExecutionCandidateResult{}
	return context.WithValue(callCtx, nestedExecutionCandidateResultKey{}, result), tracker, result
}

// BeginNestedExecutionAttempt creates a fresh child nested-execution tracker for one
// candidate plugin call and returns its context along with a getter for whether that
// specific candidate executed a nested model call.
func BeginNestedExecutionAttempt(ctx context.Context) (context.Context, func() bool) {
	attemptCtx, tracker := withScopedNestedExecutionTracker(ctx)
	return attemptCtx, tracker.hasNestedExecution
}

// RecordNestedExecutionAttemptOutcome stores whether the winning candidate plugin call
// executed a nested model request, preventing unhandled earlier candidates from
// suppressing usage publication for a later winning plugin.
func RecordNestedExecutionAttemptOutcome(ctx context.Context, nested bool) {
	if ctx == nil {
		return
	}
	if result, ok := ctx.Value(nestedExecutionCandidateResultKey{}).(*nestedExecutionCandidateResult); ok && result != nil {
		result.record(nested)
	}
}

func markNestedExecution(ctx context.Context) {
	if ctx == nil {
		return
	}
	if tracker, ok := ctx.Value(nestedExecutionTrackerKey{}).(*nestedExecutionTracker); ok && tracker != nil {
		tracker.mark()
	}
}

// WithPinnedAuthID returns a child context that requests execution on a specific auth ID.
func WithPinnedAuthID(ctx context.Context, authID string) context.Context {
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, pinnedAuthContextKey{}, authID)
}

// WithExcludedAuthIDs returns a child context that excludes specific auth IDs from selection.
func WithExcludedAuthIDs(ctx context.Context, authIDs []string) context.Context {
	if len(authIDs) == 0 {
		return ctx
	}
	filtered := make([]string, 0, len(authIDs))
	seen := make(map[string]struct{}, len(authIDs))
	for _, authID := range authIDs {
		trimmed := strings.TrimSpace(authID)
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		filtered = append(filtered, trimmed)
	}
	if len(filtered) == 0 {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, excludedAuthIDsContextKey{}, filtered)
}

// WithSelectedAuthIDCallback returns a child context that receives the selected auth ID.
func WithSelectedAuthIDCallback(ctx context.Context, callback func(string)) context.Context {
	if callback == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, selectedAuthCallbackContextKey{}, callback)
}

// WithFinalizedResponseFormatCallback returns a child context that receives the effective response_format after payload rules.
func WithFinalizedResponseFormatCallback(ctx context.Context, callback func(string)) context.Context {
	if callback == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, finalizedResponseFormatCallbackContextKey{}, callback)
}

// WithOriginalRequest returns a child context that preserves the un-defaulted original request bytes for payload rules.
func WithOriginalRequest(ctx context.Context, rawJSON []byte) context.Context {
	if len(rawJSON) == 0 {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, originalRequestContextKey{}, cloneBytes(rawJSON))
}

// PrepareStreamModelRoute resolves a stream route once and stores it on the returned context for execution.
// The boolean reports whether the route overrides normal model-to-provider resolution.
func (h *BaseAPIHandler) PrepareStreamModelRoute(ctx context.Context, handlerType string, modelName string, rawJSON []byte) (context.Context, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	decision := h.applyModelRouter(ctx, handlerType, modelName, rawJSON, true, "", modelExecutionOptions{})
	ctx = context.WithValue(ctx, preparedModelRouteContextKey{}, decision)
	hasOverride := strings.TrimSpace(decision.ExecutorPluginID) != "" || strings.TrimSpace(decision.Provider) != ""
	return ctx, hasOverride
}

func preparedModelRouteFromContext(ctx context.Context, skipRouterPluginID string) (modelRouteDecision, bool) {
	// A host.model.execute_stream callback is a nested execution. Its caller is
	// excluded from model routing, so an outer prepared route cannot be reused:
	// it may point straight back at that caller.
	if ctx == nil || strings.TrimSpace(skipRouterPluginID) != "" {
		return modelRouteDecision{}, false
	}
	decision, ok := ctx.Value(preparedModelRouteContextKey{}).(modelRouteDecision)
	return decision, ok
}

// PreparedStreamPluginExecutor returns the executor plugin ID if the prepared route targets a plugin executor.
func PreparedStreamPluginExecutor(ctx context.Context) string {
	decision, ok := preparedModelRouteFromContext(ctx, "")
	if !ok {
		return ""
	}
	return strings.TrimSpace(decision.ExecutorPluginID)
}

// PreparedStreamProviderRoute returns the provider and target model if the prepared route targets a provider route override.
func PreparedStreamProviderRoute(ctx context.Context) (string, string) {
	decision, ok := preparedModelRouteFromContext(ctx, "")
	if !ok {
		return "", ""
	}
	return strings.TrimSpace(decision.Provider), strings.TrimSpace(decision.Model)
}

// WithExecutionSessionID returns a child context tagged with a long-lived execution session ID.
func WithExecutionSessionID(ctx context.Context, sessionID string) context.Context {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, executionSessionContextKey{}, sessionID)
}

// withoutOuterTurnState detaches outer execution session, routing pins, and
// turn-scoped callbacks (such as selectedAuthIDCallback) so nested model calls
// initiated by compaction plugins cannot deadlock on outer session locks or
// mutate outer WebSocket turn state. Caller auth, cancellation, tracing, and
// usage context remain intact.
func withoutOuterTurnState(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, executionSessionContextKey{}, "")
	ctx = context.WithValue(ctx, selectedAuthCallbackContextKey{}, nil)
	ctx = context.WithValue(ctx, finalizedResponseFormatCallbackContextKey{}, nil)
	ctx = context.WithValue(ctx, executionPoolTargetCallbackContextKey{}, nil)
	ctx = context.WithValue(ctx, pinnedAuthContextKey{}, "")
	ctx = context.WithValue(ctx, excludedAuthIDsContextKey{}, nil)
	ctx = context.WithValue(ctx, originalRequestContextKey{}, nil)
	ctx = context.WithValue(ctx, preparedModelRouteContextKey{}, nil)
	ctx = context.WithValue(ctx, preparedCompactionReplayKey{}, nil)
	return ctx
}

// WithDisallowFreeAuth returns a child context that requests skipping known free-tier credentials.
func WithDisallowFreeAuth(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, disallowFreeAuthContextKey{}, true)
}

// WithImageGenerationEligibility returns a child context marking the request as an
// image generation endpoint request and recording whether global disable-image-generation
// is set to all (true).
func WithImageGenerationEligibility(ctx context.Context, globalDisabledAll bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, imageGenerationEligibilityContextKey{}, imageGenerationEligibilityContextValue{globalDisabledAll: globalDisabledAll})
}

// headersFromContext extracts the original HTTP request headers from the gin context
// embedded in the provided context. This allows session affinity selectors to read
// client-provided session headers.
func headersFromContext(ctx context.Context) http.Header {
	if ctx == nil {
		return nil
	}
	if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
		return ginCtx.Request.Header.Clone()
	}
	return nil
}

// queryFromContext extracts the original HTTP request query parameters from the
// gin context embedded in the provided context. Mirrors headersFromContext so
// model routers can observe inbound query parameters for plain HTTP requests,
// where execOptions.Query is not populated by callers.
func queryFromContext(ctx context.Context) url.Values {
	if ctx == nil {
		return nil
	}
	if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil && ginCtx.Request.URL != nil {
		return ginCtx.Request.URL.Query()
	}
	return nil
}

func pinnedAuthIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	raw := ctx.Value(pinnedAuthContextKey{})
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case []byte:
		return strings.TrimSpace(string(v))
	default:
		return ""
	}
}

func excludedAuthIDsFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	raw := ctx.Value(excludedAuthIDsContextKey{})
	ids, ok := raw.([]string)
	if !ok || len(ids) == 0 {
		return nil
	}
	return append([]string(nil), ids...)
}

func selectedAuthIDCallbackFromContext(ctx context.Context) func(string) {
	if ctx == nil {
		return nil
	}
	raw := ctx.Value(selectedAuthCallbackContextKey{})
	if callback, ok := raw.(func(string)); ok && callback != nil {
		return callback
	}
	return nil
}

func finalizedResponseFormatCallbackFromContext(ctx context.Context) func(string) {
	if ctx == nil {
		return nil
	}
	raw := ctx.Value(finalizedResponseFormatCallbackContextKey{})
	if callback, ok := raw.(func(string)); ok && callback != nil {
		return callback
	}
	return nil
}

func originalRequestFromContext(ctx context.Context) []byte {
	if ctx == nil {
		return nil
	}
	raw, ok := ctx.Value(originalRequestContextKey{}).([]byte)
	if !ok || len(raw) == 0 {
		return nil
	}
	return cloneBytes(raw)
}

func executionSessionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	raw := ctx.Value(executionSessionContextKey{})
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case []byte:
		return strings.TrimSpace(string(v))
	default:
		return ""
	}
}

func disallowFreeAuthFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	raw, ok := ctx.Value(disallowFreeAuthContextKey{}).(bool)
	return ok && raw
}

func imageGenerationEligibilityFromContext(ctx context.Context) (required bool, globalDisabledAll bool) {
	if ctx == nil {
		return false, false
	}
	val, ok := ctx.Value(imageGenerationEligibilityContextKey{}).(imageGenerationEligibilityContextValue)
	if !ok {
		return false, false
	}
	return true, val.globalDisabledAll
}

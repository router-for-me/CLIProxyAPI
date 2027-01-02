package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const (
	homeAuthCountMetadataKey  = "__cliproxy_home_auth_count"
	homeRetryRoundMetadataKey = "request_retry_round"
	// ExcludedAuthIDsMetadataKey stores credential IDs already attempted in the
	// current request retry round.
	ExcludedAuthIDsMetadataKey = cliproxyexecutor.ExcludedAuthIDsMetadataKey
	// CloseAllExecutionSessionsID asks an executor to release all active execution sessions.
	// Executors that do not support this marker may ignore it.
	CloseAllExecutionSessionsID = "__all_execution_sessions__"
)

// HomeDispatchBundle is the immutable client and registry pair for one Home lifetime.
type HomeDispatchBundle struct {
	client   homeAuthDispatcher
	registry *executionregistry.Registry
	// ignoresExclusions is set once this Home returned a credential the pick
	// excluded: an older Home server that ignores excluded_auth_ids.
	ignoresExclusions atomic.Bool
}

// A single snapshot pairs the current bundle with the next publication.
// Only the goroutine replacing a notification may close it, after the swap.
type homeDispatchState struct {
	bundle          *HomeDispatchBundle
	generation      uint64
	nextPublication chan struct{}
	done            <-chan struct{}
	planned         bool
}

// PublishHomeDispatch publishes the selectable Home lifetime as one atomic bundle.
func (m *Manager) PublishHomeDispatch(client homeAuthDispatcher, registry *executionregistry.Registry, generation uint64) *HomeDispatchBundle {
	return m.PublishManagedHomeDispatch(nil, client, registry, generation)
}

// PublishManagedHomeDispatch allows requests to wait for the next publication
// while the same supervisor is running. Standalone dispatchers pass a nil context.
func (m *Manager) PublishManagedHomeDispatch(supervisor context.Context, client homeAuthDispatcher, registry *executionregistry.Registry, generation uint64) *HomeDispatchBundle {
	if m == nil || client == nil || registry == nil {
		return nil
	}
	bundle := &HomeDispatchBundle{client: client, registry: registry}
	state := &homeDispatchState{bundle: bundle, generation: generation}
	if supervisor != nil {
		state.done = supervisor.Done()
		state.nextPublication = make(chan struct{})
	}
	if previous := m.homeDispatch.Swap(state); previous != nil && previous.nextPublication != nil {
		close(previous.nextPublication)
	}
	return bundle
}

// ClearHomeDispatchBundle removes bundle only when it still belongs to the active lifetime.
func (m *Manager) ClearHomeDispatchBundle(bundle *HomeDispatchBundle) bool {
	if m == nil || bundle == nil {
		return false
	}
	state := m.homeDispatch.Load()
	if state == nil || state.bundle != bundle {
		return false
	}
	var detached *homeDispatchState
	if state.nextPublication != nil {
		// Preserve the same notification for requests arriving on either side
		// of detach, without retaining the old client or registry.
		detached = &homeDispatchState{generation: state.generation, nextPublication: state.nextPublication, done: state.done, planned: state.plannedHandoff()}
	}
	return m.homeDispatch.CompareAndSwap(state, detached)
}

// A planned handoff starts before the old dispatcher is detached. Keep only
// its admission policy while the supervisor is establishing the replacement.
func (s *homeDispatchState) plannedHandoff() bool {
	if s.bundle == nil {
		return s.planned
	}
	return s.bundle.plannedHandoff()
}

func (b *HomeDispatchBundle) plannedHandoff() bool {
	client, ok := b.client.(interface{ RebalancePending() bool })
	return ok && client.RebalancePending()
}

// AbortHomeRebalance restores the normal outage budget on a failed handoff.
// Wake existing waiters without extending their original request budgets.
func (m *Manager) AbortHomeRebalance(supervisor context.Context, generation uint64) {
	if m == nil || supervisor == nil {
		return
	}
	state := m.homeDispatch.Load()
	if state == nil || !state.planned || state.generation != generation || state.done != supervisor.Done() {
		return
	}
	next := &homeDispatchState{generation: generation, nextPublication: make(chan struct{}), done: state.done}
	if m.homeDispatch.CompareAndSwap(state, next) {
		close(state.nextPublication)
	}
}

// HomeDispatchBundle returns the active Home lifetime bundle.
func (m *Manager) HomeDispatchBundle() *HomeDispatchBundle {
	if m == nil {
		return nil
	}
	if state := m.homeDispatch.Load(); state != nil {
		return state.bundle
	}
	return nil
}

func (s *homeDispatchState) ready() bool {
	if s == nil || s.bundle == nil {
		return false
	}
	select {
	case <-s.done:
		return false
	default:
	}
	if client, ok := s.bundle.client.(interface{ DispatchReady() bool }); ok {
		return client.DispatchReady()
	}
	return s.bundle.client.HeartbeatOK()
}

const (
	homeReconnectWait = 300 * time.Millisecond
	// An acknowledged plan can spend several database round trips handing
	// off ownership. Bound both the extra wait and the number of long waiters.
	homeRebalanceWait      = 2 * time.Second
	homeRebalanceWaitLimit = 1024
)

// WaitForHomeDispatch waits only for a previously published supervisor to
// reconnect. It neither acquires a credential nor registers a pending dispatch.
func (m *Manager) WaitForHomeDispatch(ctx context.Context) bool {
	if m == nil || !m.HomeEnabled() {
		return false
	}
	_, err := m.homeDispatchForRequest(ctx, true)
	return err == nil
}

func (m *Manager) homeDispatchForRequest(ctx context.Context, wait bool) (*HomeDispatchBundle, error) {
	if m == nil {
		return nil, homeDispatchUnavailable(nil)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	state := m.homeDispatch.Load()
	if state.ready() {
		return state.bundle, nil
	}
	if !wait || state == nil || state.nextPublication == nil || !m.HomeEnabled() {
		return nil, homeDispatchUnavailable(state)
	}

	start := home.ReconnectStart(ctx)
	if start.IsZero() {
		start = time.Now()
	}
	deadline := start.Add(homeReconnectWait)
	planned := state.plannedHandoff()
	if planned {
		if m.homeRebalanceWaiters.Add(1) > homeRebalanceWaitLimit {
			m.homeRebalanceWaiters.Add(-1)
			return nil, homeDispatchUnavailable(state)
		}
		defer m.homeRebalanceWaiters.Add(-1)
		deadline = start.Add(homeRebalanceWait)
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-state.done:
			return nil, homeDispatchUnavailable(state)
		case <-timer.C:
			return nil, homeDispatchUnavailable(state)
		case <-state.nextPublication:
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next := m.homeDispatch.Load()
		if next == nil || next.nextPublication == nil || next.generation != state.generation || next.done != state.done || !m.HomeEnabled() {
			break
		}
		state = next
		if state.ready() && time.Now().Before(deadline) {
			return state.bundle, nil
		}
		if planned && !state.plannedHandoff() {
			planned = false
			deadline = start.Add(homeReconnectWait)
			timer.Reset(time.Until(deadline))
		}
	}
	return nil, homeDispatchUnavailable(state)
}

func homeDispatchUnavailable(state *homeDispatchState) error {
	message := "home dispatch bundle unavailable"
	if state != nil && state.bundle != nil {
		message = "home control center unavailable"
	}
	return &Error{Code: "home_unavailable", Message: message, HTTPStatus: http.StatusServiceUnavailable}
}

func (b *HomeDispatchBundle) beginDispatch(decisions bool) (*executionregistry.PendingDispatch, error) {
	if decisions {
		capabilities, ok := b.client.(interface{ SupportsDecisions() bool })
		if !ok || !capabilities.SupportsDecisions() {
			return nil, &Error{Code: "unsupported_endpoint", Message: "Home does not support Decisions scheduling. Update CLIProxyAPIHome.", HTTPStatus: http.StatusBadGateway}
		}
	}
	pending, errBegin := b.registry.BeginDispatch()
	if errBegin != nil {
		return nil, &Error{Code: "home_unavailable", Message: "home execution registry unavailable", Retryable: true, HTTPStatus: http.StatusServiceUnavailable}
	}
	return pending, nil
}

// AuthorizeHomeLocalExecutor uses the currently attached Home lifetime for the
// authorization and returns its validity check for the executor.
func (m *Manager) AuthorizeHomeLocalExecutor(ctx context.Context, model string, headers http.Header, query url.Values) (home.LocalExecutorDecision, func() bool, error) {
	bundle, errDispatch := m.homeDispatchForRequest(ctx, true)
	if errDispatch != nil {
		return home.LocalExecutorDecision{}, nil, errors.New("home control center unavailable")
	}
	valid := func() bool { return m.HomeEnabled() && m.HomeDispatchBundle() == bundle && bundle.client.HeartbeatOK() }
	client, ok := bundle.client.(interface {
		AuthorizeLocalExecutor(context.Context, string, http.Header, url.Values) (home.LocalExecutorDecision, error)
	})
	if !ok {
		return home.LocalExecutorDecision{Kind: "credential"}, valid, nil
	}
	decision, errAuthorize := client.AuthorizeLocalExecutor(ctx, model, headers, query)
	if !valid() {
		return home.LocalExecutorDecision{}, nil, errors.New("home control center unavailable")
	}
	if errAuthorize == nil && decision.Kind == home.LocalExecutorDispatchKind && decision.Error == nil {
		setHomeUserAPIKeyOnGinContext(ctx, decision.Principal)
	}
	return decision, valid, errAuthorize
}

// SetHomeExecutionRegistry preserves the legacy registry API for callers that also install the current dispatcher.
func (m *Manager) SetHomeExecutionRegistry(registry *executionregistry.Registry) {
	if m == nil {
		return
	}
	m.PublishHomeDispatch(currentHomeDispatcher(), registry, 0)
}

// ClearHomeExecutionRegistry removes a matching legacy registry bundle.
func (m *Manager) ClearHomeExecutionRegistry(registry *executionregistry.Registry) bool {
	bundle := m.HomeDispatchBundle()
	if bundle == nil || bundle.registry != registry {
		return false
	}
	return m.ClearHomeDispatchBundle(bundle)
}

// HomeExecutionRegistry returns the registry from the active Home lifetime bundle.
func (m *Manager) HomeExecutionRegistry() *executionregistry.Registry {
	bundle := m.HomeDispatchBundle()
	if bundle == nil {
		return nil
	}
	return bundle.registry
}

// HomeEnabled reports whether the home control plane integration is enabled in the runtime config.
func (m *Manager) HomeEnabled() bool {
	if m == nil {
		return false
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	return cfg != nil && cfg.Home.Enabled
}

func (m *Manager) localExecutionAllowed() bool {
	return m != nil && !m.HomeEnabled()
}

func (m *Manager) localFallbackAuth(authID string) *Auth {
	if !m.localExecutionAllowed() {
		return nil
	}
	m.mu.RLock()
	auth := m.auths[strings.TrimSpace(authID)]
	m.mu.RUnlock()
	if auth == nil {
		return nil
	}
	return auth.Clone()
}

type homeErrorEnvelope struct {
	Error *homeErrorDetail `json:"error"`
}

type homeErrorDetail struct {
	BlockingReasons CredentialBlockingSummary `json:"blocking_reasons,omitempty"`
	Type            string                    `json:"type"`
	Message         string                    `json:"message"`
	Code            string                    `json:"code,omitempty"`
	Retryable       bool                      `json:"retryable,omitempty"`
	RetryAfterMS    int64                     `json:"retry_after_ms,omitempty"`
	RequestRetry    *int                      `json:"request_retry,omitempty"`
}

type homeDispatchRetryAfterError struct {
	CredentialBlockingSummary
	cause           *Error
	retryAfter      time.Duration
	requestRetry    int
	hasRequestRetry bool
}

// homeRetryRoundExhaustedError marks a terminal error produced after the
// current Home credential round has been exhausted. The wrapped error retains
// its status and retry-after metadata for the outer request retry policy.
type homeRetryRoundExhaustedError struct {
	cause            error
	retryAfter       time.Duration
	hasRetryAfter    bool
	retryNow         bool
	modelCooldown    bool
	cooldownDeadline time.Time
}

func (e *homeRetryRoundExhaustedError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	if e.IsModelCooldown() && !e.cooldownDeadline.IsZero() {
		return rewritePoolCooldownResetBody(e.cause.Error(), e.cooldownDeadline, time.Now())
	}
	return e.cause.Error()
}

func (e *homeRetryRoundExhaustedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *homeRetryRoundExhaustedError) RetryAfter() *time.Duration {
	if e == nil || !e.hasRetryAfter {
		return nil
	}
	value := e.retryAfter
	return &value
}

func (e *homeRetryRoundExhaustedError) IsModelCooldown() bool {
	return e != nil && e.modelCooldown && statusCodeFromError(e.cause) == http.StatusTooManyRequests
}

func markHomeRetryRoundExhausted(err error, retryAfter *time.Duration, retryNow bool) error {
	return markHomeRetryRoundExhaustedWithCooldown(err, retryAfter, retryNow, false)
}

func markHomeRetryRoundExhaustedWithCooldown(err error, retryAfter *time.Duration, retryNow bool, modelCooldown bool) error {
	if err == nil {
		return nil
	}
	upstreamAttempt := hasUpstreamExecutionAttempt(err)
	upstreamProvider := upstreamAttemptProviderFromError(err)
	err = unwrapUpstreamExecutionAttempt(err)
	marked := &homeRetryRoundExhaustedError{cause: err, retryNow: retryNow, modelCooldown: modelCooldown}
	if retryAfter != nil {
		marked.retryAfter = *retryAfter
		marked.hasRetryAfter = true
		if modelCooldown && *retryAfter > 0 {
			marked.cooldownDeadline = time.Now().Add(*retryAfter)
		}
	}
	if upstreamAttempt {
		return markUpstreamExecutionAttemptWithProvider(marked, upstreamProvider)
	}
	return marked
}

func isHomeRetryRoundExhausted(err error) bool {
	if err == nil {
		return false
	}
	var marker *homeRetryRoundExhaustedError
	return errors.As(err, &marker) && marker != nil
}

type homeRetryRoundTiming struct {
	retryAfter time.Duration
	immediate  bool
	invalid    bool
}

func (t *homeRetryRoundTiming) Observe(err error) {
	if t == nil || err == nil || t.immediate || t.invalid {
		return
	}
	retryAfter := retryAfterFromError(err)
	if retryAfter == nil {
		return
	}
	if *retryAfter == 0 {
		t.retryAfter = 0
		t.immediate = true
		return
	}
	if *retryAfter < 0 {
		t.retryAfter = *retryAfter
		t.invalid = true
		return
	}
	if t.retryAfter <= 0 || *retryAfter < t.retryAfter {
		t.retryAfter = *retryAfter
	}
}

func (t *homeRetryRoundTiming) RetryAfter() *time.Duration {
	if t == nil || t.immediate || (!t.invalid && t.retryAfter <= 0) {
		return nil
	}
	value := t.retryAfter
	return &value
}

func (e *homeDispatchRetryAfterError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *homeDispatchRetryAfterError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *homeDispatchRetryAfterError) StatusCode() int {
	if e == nil || e.cause == nil {
		return 0
	}
	return e.cause.HTTPStatus
}

func (e *homeDispatchRetryAfterError) RetryAfter() *time.Duration {
	if e == nil || e.retryAfter <= 0 {
		return nil
	}
	value := e.retryAfter
	return &value
}

func (e *homeDispatchRetryAfterError) RequestRetryLimit() (int, bool) {
	if e == nil || !e.hasRequestRetry {
		return 0, false
	}
	return e.requestRetry, true
}

const (
	homeUpstreamModelAttributeKey     = "home_upstream_model"
	homeForceMappingAttributeKey      = "home_force_mapping"
	homeOriginalAliasAttributeKey     = "home_original_alias"
	homeRequestRetryExceededErrorCode = "request_retry_exceeded"
)

func isHomeRequestRetryExceededError(err error) bool {
	var authErr *Error
	if !errors.As(err, &authErr) || authErr == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(authErr.Code), homeRequestRetryExceededErrorCode)
}

func isSessionAffinityRetryError(err error) bool {
	if err == nil {
		return false
	}
	var authErr *Error
	return errors.As(err, &authErr) && authErr != nil && authErr.Code == "session_auth_retry"
}

func shouldReturnLastErrorOnPickFailure(homeMode bool, lastErr error, errPick error) bool {
	if lastErr == nil || errors.Is(errPick, context.Canceled) || errors.Is(errPick, context.DeadlineExceeded) || isRequestStopError(errPick) || isSessionAffinityRetryError(errPick) {
		return false
	}
	if !homeMode {
		return true
	}
	if isSchedulerRejectError(errPick) || isHomeRequestRetryExceededError(errPick) {
		return true
	}
	var authErr *Error
	if !errors.As(errPick, &authErr) || authErr == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(authErr.Code)) {
	case "auth_not_found", "auth_unavailable":
		return true
	default:
		return false
	}
}

func isHomeNextRoundImmediatelyAvailable(err error) bool {
	var authErr *Error
	if !errors.As(err, &authErr) || authErr == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(authErr.Code), "auth_unavailable")
}

func pendingHomeRetryRoundDelay(err error, maxWait time.Duration, retryLimit *int, acceptRemoteRetryLimit bool) (time.Duration, bool) {
	if err == nil || isHomeRetryRoundExhausted(err) {
		return 0, false
	}
	var homeCooldown *homeDispatchRetryAfterError
	if !errors.As(err, &homeCooldown) || homeCooldown == nil {
		return 0, false
	}
	observeHomeCooldownRetryLimit(homeCooldown, retryLimit, acceptRemoteRetryLimit)
	retryAfter := homeCooldown.RetryAfter()
	if retryAfter == nil || *retryAfter <= 0 || maxWait <= 0 || *retryAfter > maxWait {
		return 0, false
	}
	return *retryAfter, true
}

func homeAuthAlreadyTried(tried map[string]struct{}, authID string) bool {
	authID = strings.TrimSpace(authID)
	if authID == "" || len(tried) == 0 {
		return false
	}
	_, ok := tried[authID]
	return ok
}

func repeatedHomeAuthError() *Error {
	return &Error{
		Code:       homeRequestRetryExceededErrorCode,
		Message:    "home returned a previously tried auth",
		HTTPStatus: http.StatusServiceUnavailable,
	}
}

type homeAuthDispatchResponse struct {
	SelectionID    string                   `json:"selection_id,omitempty"`
	Model          string                   `json:"model"`
	Provider       string                   `json:"provider"`
	ExecutorPlugin string                   `json:"executor_plugin,omitempty"`
	AuthIndex      string                   `json:"auth_index"`
	UserAPIKey     string                   `json:"user_api_key"`
	RequestRetry   *int                     `json:"request_retry,omitempty"`
	ForceMapping   bool                     `json:"force_mapping"`
	OriginalAlias  string                   `json:"original_alias"`
	ModelInfo      *homeDispatchModelInfo   `json:"model_info,omitempty"`
	CopilotCatalog *copilot.CatalogSnapshot `json:"copilot_catalog,omitempty"`
	Auth           Auth                     `json:"auth"`
}

// HomePluginExecutorResolver exposes the live plugin executors that accept Home credentials.
type HomePluginExecutorResolver interface {
	HomeExecutorPlugins() map[string][]string
	ResolveHomePluginExecutor(pluginID, authProvider string) (ProviderExecutor, error)
}

// SetHomePluginExecutorResolver installs the plugin host for Home dispatch.
func (m *Manager) SetHomePluginExecutorResolver(resolver HomePluginExecutorResolver) {
	m.mu.Lock()
	m.homePluginExecutors = resolver
	m.mu.Unlock()
}

type homeDispatchModelInfo struct {
	ID                         string                       `json:"id"`
	Type                       string                       `json:"type,omitempty"`
	InputTokenLimit            int                          `json:"inputTokenLimit,omitempty"`
	OutputTokenLimit           int                          `json:"outputTokenLimit,omitempty"`
	ContextLength              int                          `json:"context_length,omitempty"`
	MaxCompletionTokens        int                          `json:"max_completion_tokens,omitempty"`
	Thinking                   *registry.ThinkingSupport    `json:"thinking,omitempty"`
	NativeCapabilities         *registry.NativeCapabilities `json:"native_capabilities,omitempty"`
	SupportsDecisions          *bool                        `json:"supports_decisions,omitempty"`
	SupportConfigurationUpdate *bool                        `json:"support_configuration_update,omitempty"`
	UserDefined                bool                         `json:"user_defined"`
}

func (m *homeDispatchModelInfo) registryModelInfo() *registry.ModelInfo {
	if m == nil || strings.TrimSpace(m.ID) == "" {
		return nil
	}
	return &registry.ModelInfo{
		ID:                         strings.TrimSpace(m.ID),
		Type:                       strings.TrimSpace(m.Type),
		InputTokenLimit:            m.InputTokenLimit,
		OutputTokenLimit:           m.OutputTokenLimit,
		ContextLength:              m.ContextLength,
		MaxCompletionTokens:        m.MaxCompletionTokens,
		Thinking:                   m.Thinking,
		NativeCapabilities:         m.NativeCapabilities,
		SupportsDecisions:          m.SupportsDecisions != nil && *m.SupportsDecisions,
		SupportConfigurationUpdate: m.SupportConfigurationUpdate != nil && *m.SupportConfigurationUpdate,
		UserDefined:                m.UserDefined,
	}
}

type homeDispatchSessionHierarchyDispatcher interface {
	RPopAuthWithSessionHierarchy(ctx context.Context, requestedModel string, sessionID string, parentSessionID string, headers http.Header, count int, credentialPolicy string, retryRound *int, excludedAuthIDs []string, pinnedAuthID string) ([]byte, error)
}

type homeAuthDispatcher interface {
	HeartbeatOK() bool
	RPopAuth(ctx context.Context, requestedModel string, sessionID string, headers http.Header, count int) ([]byte, error)
	AbortAmbiguousDispatch()
}

type homeDispatchConstraintsDispatcher interface {
	RPopAuthWithConstraints(ctx context.Context, requestedModel string, sessionID string, headers http.Header, count int, excludedAuthIDs []string, pinnedAuthID string) ([]byte, error)
}

type homeDispatchRetryRoundConstraintsDispatcher interface {
	RPopAuthWithRetryRoundConstraints(ctx context.Context, requestedModel string, sessionID string, headers http.Header, count int, retryRound int, excludedAuthIDs []string, pinnedAuthID string) ([]byte, error)
}

type homeCredentialPolicyDispatcher interface {
	RPopAuthWithPolicy(ctx context.Context, requestedModel string, sessionID string, headers http.Header, count int, credentialPolicy string) ([]byte, error)
}

type homeCredentialPolicyConstraintsDispatcher interface {
	RPopAuthWithPolicyAndConstraints(ctx context.Context, requestedModel string, sessionID string, headers http.Header, count int, credentialPolicy string, excludedAuthIDs []string, pinnedAuthID string) ([]byte, error)
}

type homeCredentialPolicyRetryRoundConstraintsDispatcher interface {
	RPopAuthWithPolicyAndRetryRoundConstraints(ctx context.Context, requestedModel string, sessionID string, headers http.Header, count int, credentialPolicy string, retryRound int, excludedAuthIDs []string, pinnedAuthID string) ([]byte, error)
}

var currentHomeDispatcher = func() homeAuthDispatcher {
	return home.Current()
}

func setHomeUserAPIKeyOnGinContext(ctx context.Context, apiKey string) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" || ctx == nil {
		return
	}
	coreusage.SetCapturedAPIKey(ctx, apiKey)
	ginCtx, ok := ctx.Value("gin").(interface{ Set(string, any) })
	if !ok || ginCtx == nil {
		return
	}
	ginCtx.Set("userApiKey", apiKey)
}

func homeDispatchHeaders(ctx context.Context, headers http.Header) http.Header {
	var out http.Header
	ensureCloned := func() {
		if out != nil {
			return
		}
		out = headers.Clone()
		if out == nil {
			out = http.Header{}
		}
	}
	if IsCodexClientRequest(ctx, headers) && !IsCodexClientUserAgent(headerValueFromHTTPHeader(headers, "User-Agent")) {
		ensureCloned()
		out.Set("User-Agent", "codex_cli_rs")
	}
	if apiKey, ok := homeQueryCredentialFromContext(ctx); ok {
		ensureCloned()
		if out.Get("Authorization") == "" && out.Get("X-Goog-Api-Key") == "" && out.Get("X-Api-Key") == "" {
			out.Set("X-Goog-Api-Key", apiKey)
		}
	}
	if out != nil {
		return out
	}
	return headers
}

// homeDispatchHeadersForSession extends homeDispatchHeaders by aligning a
// superseded generic X-Session-ID header when CPA resolved a higher-priority
// harness body session (such as Claude Code metadata.user_id or an official
// Antigravity systemInstruction triplet), so Home does not route by the stale
// generic X-Session-ID header.
func homeDispatchHeadersForSession(ctx context.Context, headers http.Header, sessionID string) http.Header {
	out := homeDispatchHeaders(ctx, headers)
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || out == nil {
		return out
	}
	if headerValueFromHTTPHeader(out, "X-Session-ID") == "" {
		return out
	}
	shouldOverride := (strings.HasPrefix(sessionID, "agy:") && headerValueFromHTTPHeader(out, "X-Http-Session-Id") == "") ||
		(strings.HasPrefix(sessionID, "claude:") && headerValueFromHTTPHeader(out, "X-Claude-Code-Session-Id") == "")
	if !shouldOverride {
		return out
	}
	cloned := out.Clone()
	for k := range cloned {
		if strings.EqualFold(k, "X-Session-ID") {
			delete(cloned, k)
		}
	}
	cloned.Set("X-Session-ID", sessionID)
	return cloned
}

// Keep the derived identity on the Copilot lookup or attempt's own metadata.
func setHomeCopilotCallerScope(ctx context.Context, opts *cliproxyexecutor.Options) {
	const key = cliproxyexecutor.CallerScopeMetadataKey
	current := stringMetadataValue(opts.Metadata, key)
	caller := current
	if opts.WebsocketCallerScope != nil {
		caller = *opts.WebsocketCallerScope
	}
	if caller == "" {
		caller = homeContinuationCallerScope(ctx, opts.Headers)
	}
	if caller == current {
		return
	}
	opts.Metadata = maps.Clone(opts.Metadata)
	if caller == "" {
		delete(opts.Metadata, key)
		return
	}
	opts.EnsureMetadata()[key] = caller
}

// homeContinuationCallerScope binds a turn to the credentials actually sent to
// Home. Ordinary HTTP requests have no authenticated principal before RPOP.
func homeContinuationCallerScope(ctx context.Context, headers http.Header) string {
	forwarded := homeDispatchHeaders(ctx, headers)
	authorization := strings.TrimSpace(forwarded.Get("Authorization"))
	if scheme, value, found := strings.Cut(authorization, " "); found && strings.EqualFold(scheme, "Bearer") {
		authorization = strings.TrimSpace(value)
	}
	var scope strings.Builder
	for _, key := range []string{authorization, strings.TrimSpace(forwarded.Get("X-Goog-Api-Key")), strings.TrimSpace(forwarded.Get("X-Api-Key"))} {
		if key != "" {
			fmt.Fprintf(&scope, "%d:%s", len(key), key)
		}
	}
	return cliproxysession.CallerScope(scope.String())
}

func homeQueryCredentialFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	if queryCtx, ok := ctx.Value("gin").(interface{ Query(string) string }); ok && queryCtx != nil {
		if apiKey := strings.TrimSpace(queryCtx.Query("key")); apiKey != "" {
			return apiKey, true
		}
		if apiKey := strings.TrimSpace(queryCtx.Query("auth_token")); apiKey != "" {
			return apiKey, true
		}
	}
	ginCtx, ok := ctx.Value("gin").(interface{ Get(string) (any, bool) })
	if !ok || ginCtx == nil {
		return "", false
	}
	rawMetadata, ok := ginCtx.Get("accessMetadata")
	if !ok {
		return "", false
	}
	source := accessMetadataSource(rawMetadata)
	if source != "query-key" && source != "query-auth-token" {
		return "", false
	}
	rawAPIKey, ok := ginCtx.Get("userApiKey")
	if !ok {
		return "", false
	}
	apiKey := contextStringValue(rawAPIKey)
	if apiKey == "" {
		return "", false
	}
	return apiKey, true
}

func accessMetadataSource(raw any) string {
	switch v := raw.(type) {
	case map[string]string:
		return strings.TrimSpace(v["source"])
	case map[string]any:
		return contextStringValue(v["source"])
	default:
		return ""
	}
}

func contextStringValue(raw any) string {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case []byte:
		return strings.TrimSpace(string(v))
	default:
		return ""
	}
}

func homeExecutionSessionIDFromMetadata(meta map[string]any) string {
	if len(meta) == 0 {
		return ""
	}
	raw, ok := meta[cliproxyexecutor.ExecutionSessionMetadataKey]
	if !ok || raw == nil {
		return ""
	}
	switch value := raw.(type) {
	case string:
		return strings.TrimSpace(value)
	case []byte:
		return strings.TrimSpace(string(value))
	default:
		return ""
	}
}

type homeSessionSelectionKey struct {
	credentialID string
	routeModel   string
}

func (m *Manager) lockHomeWebsocketSession(ctx context.Context, opts cliproxyexecutor.Options) func() {
	if m == nil || !cliproxyexecutor.DownstreamWebsocket(ctx) {
		return nil
	}
	sessionID := homeExecutionSessionIDFromMetadata(opts.Metadata)
	if sessionID == "" {
		return nil
	}
	lock, _ := m.homeSessionLocks.LoadOrStore(sessionID, &sync.Mutex{})
	mutex, ok := lock.(*sync.Mutex)
	if !ok || mutex == nil {
		return nil
	}
	mutex.Lock()
	return mutex.Unlock
}

func (m *Manager) retainedHomeSessionSelection(ctx context.Context, opts cliproxyexecutor.Options, model string, excludedAuthIDs map[string]struct{}) (*HomeDispatchSelection, bool, error) {
	if m == nil || !cliproxyexecutor.DownstreamWebsocket(ctx) {
		return nil, false, nil
	}
	sessionID := homeExecutionSessionIDFromMetadata(opts.Metadata)
	credentialID := pinnedAuthIDFromMetadata(opts.Metadata)
	if sessionID == "" {
		return nil, false, nil
	}

	routeModel, validRouteModel := validCanonicalHomeConcurrencyModelKey(model)
	var retained *HomeDispatchSelection
	var ended []*HomeDispatchSelection
	fallbackAttempt := homeAuthCountFromMetadata(opts.Metadata) > 1 || homeRetryRoundFromMetadata(opts.Metadata) > 0
	m.mu.Lock()
	selections := m.homeSessionSelections[sessionID]
	for key, selection := range selections {
		if selection == nil {
			delete(selections, key)
			continue
		}
		matchesCredential := credentialID == "" || key.credentialID == credentialID
		matchesRoute := validRouteModel && key.routeModel == routeModel
		_, excluded := excludedAuthIDs[strings.TrimSpace(key.credentialID)]
		if !fallbackAttempt && !excluded && matchesCredential && selection.Active() && matchesRoute && retained == nil {
			retained = selection
			continue
		}
		delete(selections, key)
		ended = append(ended, selection)
	}
	if len(selections) == 0 {
		delete(m.homeSessionSelections, sessionID)
	}
	m.mu.Unlock()

	for _, selection := range ended {
		if errWait := m.endHomeSelectionBeforeExcludedRedispatch(ctx, selection, "target_changed", excludedAuthIDs); errWait != nil {
			return nil, false, errWait
		}
	}
	return retained, retained != nil, nil
}

func (m *Manager) predictedHomeConcurrencyModel(auth *Auth, routeModel string) (string, bool) {
	requestedModel := RewriteModelForAuth(routeModel, auth)
	aliasResult := m.resolveExecutionAliasResultForRequested(auth, requestedModel)
	upstreamModel := executionAliasPoolModel(auth, requestedModel, aliasResult)
	if pool := m.resolveOpenAICompatUpstreamModelPool(auth, upstreamModel); len(pool) != 0 {
		if len(pool) != 1 {
			return "", false
		}
		upstreamModel = pool[0]
	} else {
		upstreamModel = m.applyAPIKeyModelAlias(auth, upstreamModel)
	}
	return validCanonicalHomeConcurrencyModelKey(upstreamModel)
}

func (m *Manager) endMismatchedHomeSessionSelections(ctx context.Context, sessionID, credentialID, model string, waitForAck bool) error {
	if m == nil || sessionID == "" {
		return nil
	}
	routeModel, validRouteModel := validCanonicalHomeConcurrencyModelKey(model)
	var ended []*HomeDispatchSelection
	m.mu.Lock()
	selections := m.homeSessionSelections[sessionID]
	for key, selection := range selections {
		if selection == nil {
			delete(selections, key)
			continue
		}
		matchesRoute := validRouteModel && key.routeModel == routeModel
		if key.credentialID == credentialID && matchesRoute {
			continue
		}
		delete(selections, key)
		ended = append(ended, selection)
	}
	if len(selections) == 0 {
		delete(m.homeSessionSelections, sessionID)
	}
	m.mu.Unlock()
	for _, selection := range ended {
		if !waitForAck {
			selection.End("target_changed")
			continue
		}
		if errWait := m.endHomeSelectionBeforeRedispatch(ctx, selection, "target_changed"); errWait != nil {
			return errWait
		}
	}
	return nil
}

func (m *Manager) endHomeSelectionBeforeRedispatch(ctx context.Context, selection *HomeDispatchSelection, reason string) error {
	if selection == nil {
		return nil
	}
	ticket := selection.EndWithRelease(reason)
	if ticket == nil {
		return nil
	}

	waitCtx := ctx
	if waitCtx == nil {
		waitCtx = context.Background()
	}
	waitCtx, cancelWait := context.WithTimeout(waitCtx, m.homeCPACancelBound())
	defer cancelWait()
	errWait := ticket.Wait(waitCtx)
	if errWait == nil || ctx == nil || ctx.Err() == nil {
		// A wait the caller's own cancellation cut short did not wait for the release.
		selection.releaseWaited.Store(true)
	}
	if errWait != nil {
		return &Error{Code: "home_unavailable", Message: homeReleaseAckTimeoutMessage + errWait.Error(), Retryable: true, HTTPStatus: http.StatusServiceUnavailable}
	}
	return nil
}

func (m *Manager) homeCPACancelBound() time.Duration {
	bound := internalconfig.CredentialConcurrencyConfig{}.WithDefaults().CPACancelBound
	if m != nil {
		if cfg, ok := m.runtimeConfig.Load().(*internalconfig.Config); ok && cfg != nil {
			bound = cfg.CredentialConcurrency.WithDefaults().CPACancelBound
		}
	}
	return bound
}

func (m *Manager) retainHomeWebsocketSelection(ctx context.Context, opts cliproxyexecutor.Options, model string, selection *HomeDispatchSelection) bool {
	if m == nil || selection == nil || !selection.Retained() || !cliproxyexecutor.DownstreamWebsocket(ctx) {
		return false
	}
	selectionAuth := selection.CloneAuth()
	if selectionAuth == nil {
		return false
	}
	sessionID := homeExecutionSessionIDFromMetadata(opts.Metadata)
	credentialID := strings.TrimSpace(selectionAuth.ID)
	routeModel, validRouteModel := validCanonicalHomeConcurrencyModelKey(model)
	if selection.accountedModel == "" {
		selection.accountedModel, _ = m.predictedHomeConcurrencyModel(selectionAuth, model)
	}
	if sessionID == "" || credentialID == "" || !validRouteModel || selection.accountedModel == "" {
		return false
	}
	_ = m.endMismatchedHomeSessionSelections(ctx, sessionID, credentialID, routeModel, false)
	m.rememberHomeRuntimeAuth(sessionID, selectionAuth)
	if !selection.Active() {
		return false
	}
	key := homeSessionSelectionKey{credentialID: credentialID, routeModel: routeModel}
	m.mu.Lock()
	if m.homeSessionSelections == nil {
		m.homeSessionSelections = make(map[string]map[homeSessionSelectionKey]*HomeDispatchSelection)
	}
	selections := m.homeSessionSelections[sessionID]
	if selections == nil {
		selections = make(map[homeSessionSelectionKey]*HomeDispatchSelection)
		m.homeSessionSelections[sessionID] = selections
	}
	previous := selections[key]
	selections[key] = selection
	m.mu.Unlock()
	if previous != nil && previous != selection {
		previous.End("target_replaced")
	}
	return true
}

func (m *Manager) clearHomeSessionLocks() {
	if m == nil {
		return
	}
	m.homeSessionLocks.Range(func(key, _ any) bool {
		m.homeSessionLocks.Delete(key)
		return true
	})
}

func (m *Manager) takeHomeSessionSelectionsLocked(sessionID string) []*HomeDispatchSelection {
	if m == nil {
		return nil
	}
	selections := m.homeSessionSelections[sessionID]
	delete(m.homeSessionSelections, sessionID)
	result := make([]*HomeDispatchSelection, 0, len(selections))
	for _, selection := range selections {
		result = append(result, selection)
	}
	return result
}

func (m *Manager) takeAllHomeSessionSelectionsLocked() []*HomeDispatchSelection {
	if m == nil {
		return nil
	}
	result := make([]*HomeDispatchSelection, 0)
	for sessionID, selections := range m.homeSessionSelections {
		delete(m.homeSessionSelections, sessionID)
		for _, selection := range selections {
			result = append(result, selection)
		}
	}
	return result
}

func (m *Manager) clearHomeRuntimeAuths() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.clearHomeRuntimeAuthsLocked()
	selections := m.takeAllHomeSessionSelectionsLocked()
	m.mu.Unlock()
	m.homeSessionAliases.clear()
	for _, selection := range selections {
		selection.End("home_disabled")
	}
}

func (m *Manager) clearHomeRuntimeAuthsLocked() {
	if m == nil {
		return
	}
	m.homeRuntimeAuths = make(map[string]map[string]*Auth)
	m.homeRuntimeAuthOwners = make(map[string]map[string]*HomeDispatchSelection)
}

func (m *Manager) clearHomeRuntimeAuthsForSessionLocked(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if m == nil || sessionID == "" {
		return
	}
	delete(m.homeRuntimeAuths, sessionID)
	delete(m.homeRuntimeAuthOwners, sessionID)
}

func (m *Manager) bindHomeSelectionRuntimeAuth(ctx context.Context, opts cliproxyexecutor.Options, selection *HomeDispatchSelection) error {
	if m == nil || selection == nil || !cliproxyexecutor.DownstreamWebsocket(ctx) {
		return nil
	}
	selectionAuth := selection.CloneAuth()
	if selectionAuth == nil || !AuthWebsocketsEnabled(selectionAuth) {
		return nil
	}
	sessionID := homeExecutionSessionIDFromMetadata(opts.Metadata)
	authID := strings.TrimSpace(selectionAuth.ID)
	if sessionID == "" || authID == "" || !selection.runtimeAuthBound.CompareAndSwap(false, true) {
		return nil
	}
	m.rememberHomeSelectionRuntimeAuth(sessionID, selection)
	if errBind := selection.Bind(func() error {
		if !selection.retained.Load() {
			m.forgetHomeRuntimeAuth(sessionID, authID, selection)
		}
		return nil
	}); errBind != nil {
		selection.runtimeAuthBound.Store(false)
		m.forgetHomeRuntimeAuth(sessionID, authID, selection)
		return errBind
	}
	return nil
}

func (m *Manager) rememberHomeSelectionRuntimeAuth(sessionID string, selection *HomeDispatchSelection) {
	if m == nil || selection == nil {
		return
	}
	selectionAuth := selection.CloneAuth()
	if selectionAuth == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	authID := strings.TrimSpace(selectionAuth.ID)
	if sessionID == "" || authID == "" {
		return
	}
	m.mu.Lock()
	if m.homeRuntimeAuths == nil {
		m.homeRuntimeAuths = make(map[string]map[string]*Auth)
	}
	if m.homeRuntimeAuthOwners == nil {
		m.homeRuntimeAuthOwners = make(map[string]map[string]*HomeDispatchSelection)
	}
	if m.homeRuntimeAuths[sessionID] == nil {
		m.homeRuntimeAuths[sessionID] = make(map[string]*Auth)
	}
	if m.homeRuntimeAuthOwners[sessionID] == nil {
		m.homeRuntimeAuthOwners[sessionID] = make(map[string]*HomeDispatchSelection)
	}
	m.homeRuntimeAuths[sessionID][authID] = selectionAuth
	m.homeRuntimeAuthOwners[sessionID][authID] = selection
	m.mu.Unlock()
}

func (m *Manager) replaceHomeSelectionAuth(selection *HomeDispatchSelection, auth *Auth) {
	if m == nil || selection == nil || auth == nil {
		return
	}
	m.mu.Lock()
	selection.ReplaceAuth(auth)
	updated := selection.CloneAuth()
	if updated == nil {
		m.mu.Unlock()
		return
	}
	for sessionID, owners := range m.homeRuntimeAuthOwners {
		sessionAuths := m.homeRuntimeAuths[sessionID]
		if sessionAuths == nil {
			continue
		}
		for authID, owner := range owners {
			if owner != selection {
				continue
			}
			if existing, exists := sessionAuths[authID]; !exists || existing == nil {
				continue
			}
			sessionAuths[authID] = updated.Clone()
		}
	}
	m.mu.Unlock()
}

func (m *Manager) forgetHomeRuntimeAuth(sessionID string, authID string, owner *HomeDispatchSelection) {
	sessionID = strings.TrimSpace(sessionID)
	authID = strings.TrimSpace(authID)
	if m == nil || sessionID == "" || authID == "" {
		return
	}
	m.mu.Lock()
	owners := m.homeRuntimeAuthOwners[sessionID]
	if owner != nil && owners[authID] != owner {
		m.mu.Unlock()
		return
	}
	sessionAuths := m.homeRuntimeAuths[sessionID]
	delete(sessionAuths, authID)
	delete(owners, authID)
	if len(sessionAuths) == 0 {
		delete(m.homeRuntimeAuths, sessionID)
	}
	if len(owners) == 0 {
		delete(m.homeRuntimeAuthOwners, sessionID)
	}
	m.mu.Unlock()
}

func (m *Manager) rememberHomeRuntimeAuth(sessionID string, auth *Auth) {
	sessionID = strings.TrimSpace(sessionID)
	authID := ""
	if auth != nil {
		authID = strings.TrimSpace(auth.ID)
	}
	if m == nil || auth == nil || sessionID == "" || authID == "" || !AuthWebsocketsEnabled(auth) {
		return
	}
	m.mu.Lock()
	if m.homeRuntimeAuths == nil {
		m.homeRuntimeAuths = make(map[string]map[string]*Auth)
	}
	sessionAuths := m.homeRuntimeAuths[sessionID]
	if sessionAuths == nil {
		sessionAuths = make(map[string]*Auth)
		m.homeRuntimeAuths[sessionID] = sessionAuths
	}
	sessionAuths[authID] = auth.Clone()
	m.mu.Unlock()
}

func (m *Manager) homeRuntimeAuthByID(sessionID string, authID string) (*Auth, ProviderExecutor, string, bool) {
	sessionID = strings.TrimSpace(sessionID)
	authID = strings.TrimSpace(authID)
	if m == nil || sessionID == "" || authID == "" {
		return nil, nil, "", false
	}
	m.mu.RLock()
	sessionAuths := m.homeRuntimeAuths[sessionID]
	auth := sessionAuths[authID]
	m.mu.RUnlock()
	if auth == nil || !AuthWebsocketsEnabled(auth) {
		return nil, nil, "", false
	}
	logicalProvider := strings.ToLower(strings.TrimSpace(auth.Provider))
	executorKey := executorKeyFromAuth(auth)
	if logicalProvider == "" || executorKey == "" {
		return nil, nil, "", false
	}
	executor, ok := m.Executor(executorKey)
	if !ok && auth.Attributes != nil && strings.TrimSpace(auth.Attributes["base_url"]) != "" {
		executor, ok = m.Executor("openai-compatibility")
	}
	if !ok {
		return nil, nil, "", false
	}
	return auth.Clone(), executor, logicalProvider, true
}

func (m *Manager) hasAlternativeHomeTargetForModel(ctx context.Context, model string, opts cliproxyexecutor.Options, excludedAuthID string) bool {
	if m == nil || !m.HomeEnabled() {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeOpts := opts
	probeOpts.Metadata = cloneRequestMetadata(opts.Metadata)
	delete(probeOpts.Metadata, cliproxyexecutor.PinnedAuthMetadataKey)
	delete(probeOpts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey)
	delete(probeOpts.Metadata, cliproxyexecutor.SelectedAuthCallbackMetadataKey)
	delete(probeOpts.Metadata, cliproxyexecutor.FinalizedResponseFormatCallbackMetadataKey)
	probeOpts = withHomeRetryRound(probeOpts, 0)
	probeOpts = withHomeAuthCount(probeOpts, 2)
	if excludedAuthID != "" {
		probeOpts = withHomeExcludedAuthIDs(probeOpts, map[string]struct{}{excludedAuthID: {}})
	}
	selection, errSelection := m.pickHomeDispatchSelection(ctx, model, probeOpts)
	if errSelection != nil || selection == nil {
		return false
	}
	selectionAuth := selection.CloneAuth()
	_ = m.endHomeSelectionBeforeRedispatch(ctx, selection, "replay_target_probe")
	if selectionAuth == nil {
		return false
	}
	candidateID := strings.TrimSpace(selectionAuth.ID)
	return candidateID != "" && candidateID != excludedAuthID
}

func (m *Manager) pickNextViaHome(ctx context.Context, model string, opts cliproxyexecutor.Options, tried map[string]struct{}) (*Auth, ProviderExecutor, string, error) {
	if m == nil {
		return nil, nil, "", &Error{Code: "auth_not_found", Message: "no auth available"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	selection, errSelection := m.pickHomeDispatchSelection(ctx, model, withHomeExcludedAuthIDs(opts, tried))
	if errSelection != nil {
		return nil, nil, "", errSelection
	}
	selectionAuth := selection.CloneAuth()
	if selectionAuth == nil || homeAuthAlreadyTried(tried, selectionAuth.ID) {
		selection.End("repeated_auth")
		return nil, nil, "", repeatedHomeAuthError()
	}
	auth := selection.CloneAuthForRoute(model)
	executor := selection.Executor
	provider := selection.Provider
	selection.End("legacy_selection_unbound")
	return auth, executor, provider, nil
}

func (m *Manager) pickHomeDispatchSelection(ctx context.Context, model string, opts cliproxyexecutor.Options) (*HomeDispatchSelection, error) {
	if m == nil {
		return nil, &Error{Code: "auth_not_found", Message: "no auth available"}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	requestedModel := strings.TrimSpace(model)
	if requestedModel == "" {
		requestedModel = requestedModelFromMetadata(opts.Metadata, model)
	}
	pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
	if committedID := committedAntigravityCredentialID(ctx); committedID != "" {
		if pinnedAuthID != "" && pinnedAuthID != committedID {
			return nil, antigravityCredentialReplayError()
		}
		pinnedAuthID = committedID
	}
	retryRound := homeRetryRoundFromMetadata(opts.Metadata)
	excludedAuthIDList := homeExcludedAuthIDsFromMetadata(opts.Metadata)
	excludedAuthIDs := make(map[string]struct{}, len(excludedAuthIDList))
	for _, authID := range excludedAuthIDList {
		excludedAuthIDs[authID] = struct{}{}
	}
	setHomeCopilotCallerScope(ctx, &opts)
	isCountTokens := isCountTokensOperationMetadata(opts.Metadata)
	isAntigravityKeepalive := !isCountTokens && cliproxysession.IsAntigravityPromptCacheKeepalivePayload(opts.OriginalRequest)
	setAntigravityKeepaliveMetadata(&opts, isAntigravityKeepalive)
	var sessionRes homeDispatchSessionResult
	if isAntigravityKeepalive {
		if opts.Metadata == nil && requestedModel != "" {
			opts.EnsureMetadata()
		}
		if opts.Metadata != nil && opts.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] == nil && requestedModel != "" {
			opts.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] = requestedModel
		}
		sessionRes = m.resolveHomeDispatchSession(opts)
		if !sessionRes.keepaliveBound || !isRealHomeBoundAuthID(sessionRes.matchedLCPAuthID) {
			return nil, unboundKeepaliveError()
		}
		boundKeepaliveAuthID := strings.TrimSpace(sessionRes.matchedLCPAuthID)
		if pinnedAuthID != "" && pinnedAuthID != boundKeepaliveAuthID {
			return nil, unboundKeepaliveError()
		}
		pinnedAuthID = boundKeepaliveAuthID
	}
	retained, retainedOK, errRetained := m.retainedHomeSessionSelection(ctx, opts, requestedModel, excludedAuthIDs)
	if errRetained != nil {
		return nil, errRetained
	}
	if retainedOK {
		if _, guarded := ctx.Value(homeAntigravityContinuationKey{}).(homeAntigravityContinuation); guarded {
			retainedAuth := retained.CloneAuth()
			if retainedAuth == nil {
				retained.End("continuation_auth_invalid")
				return nil, &Error{Code: "invalid_auth", Message: "retained Home selection has no credential", HTTPStatus: http.StatusBadGateway}
			}
			if errContinuation := checkHomeAntigravityContinuation(ctx, retainedAuth.Provider, retainedAuth.ID); errContinuation != nil {
				retained.End("continuation_auth_invalid")
				return nil, errContinuation
			}
		}
		if isAntigravityKeepalive {
			retainedAuth := retained.CloneAuth()
			if retainedAuth == nil || strings.TrimSpace(retainedAuth.ID) != pinnedAuthID {
				return nil, &Error{Code: "auth_not_found", Message: "keepalive dispatch auth does not match bound session auth", HTTPStatus: http.StatusServiceUnavailable}
			}
		}
		if opts.Metadata != nil {
			if retained.CanonicalSessionID != "" {
				opts.Metadata[homeDispatchedCanonicalSessionIDMetadataKey] = retained.CanonicalSessionID
			} else {
				delete(opts.Metadata, homeDispatchedCanonicalSessionIDMetadataKey)
			}
		}
		return retained, nil
	}
	if errLoss := cliproxyexecutor.WebsocketInputLossError(ctx); errLoss != nil {
		return nil, errLoss
	}
	if sessionID := homeExecutionSessionIDFromMetadata(opts.Metadata); sessionID != "" {
		if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) && pinnedAuthID != "" {
			if _, excluded := excludedAuthIDs[pinnedAuthID]; !excluded {
				if _, ok := m.GetExecutionSessionAuthByID(sessionID, pinnedAuthID); ok {
					return nil, &cliproxyexecutor.UpstreamWebsocketTurnError{FullContextRequired: true}
				}
			}
		}
		if pinnedAuthID != "" {
			if errEnd := m.endMismatchedHomeSessionSelections(ctx, sessionID, pinnedAuthID, requestedModel, true); errEnd != nil {
				return nil, errEnd
			}
		}
	}

	// Only the first acquisition may wait. Never park a pending dispatch or
	// replay a request already sent to Home during a lifetime transition.
	first := retryRound == 0 && homeAuthCountFromMetadata(opts.Metadata) == 1
	acquisitionStart := time.Now()
	bundle, errDispatch := m.homeDispatchForRequest(ctx, first)
	if errDispatch != nil {
		return nil, errDispatch
	}
	client := bundle.client
	registry := bundle.registry
	if pinnedAuthID != "" {
		if _, excluded := excludedAuthIDs[pinnedAuthID]; excluded {
			return nil, &Error{Code: "auth_not_found", Message: "pinned auth is unavailable in the current retry round", HTTPStatus: http.StatusServiceUnavailable}
		}
	}
	decisions := opts.SourceFormat == translator.FormatOpenAIDecisions
	pending, errBegin := bundle.beginDispatch(decisions)
	if errBegin != nil {
		return nil, errBegin
	}

	if !isAntigravityKeepalive {
		if opts.Metadata != nil {
			if opts.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] == nil && requestedModel != "" {
				opts.Metadata[cliproxyexecutor.SessionAffinityModelMetadataKey] = requestedModel
			}
		}
		sessionRes = m.resolveHomeDispatchSession(opts)
	}
	lcpID := sessionMetadataString(opts.Metadata, cliproxyexecutor.LCPAffinitySessionIDMetadataKey)
	expectedAffinityProvider := homeAffinityProvider(opts)
	defaultLCP := lcpID != "" && expectedAffinityProvider == ""
	var routeKey, expectedRouteGrant string
	var expectedRouteVersion uint64
	var verifiedRoute bool
	if defaultLCP {
		routeKey = homeLCPRouteKey(opts.Metadata, lcpID)
		if routeKey == "" {
			pending.End()
			return nil, &Error{Code: "session_auth_unavailable", Message: "Home session has no verified caller scope", HTTPStatus: http.StatusServiceUnavailable}
		}
		boundKey := routeKey
		if sessionRes.lcpBoundSessionID != "" {
			boundKey = homeLCPRouteKey(opts.Metadata, sessionRes.lcpBoundSessionID)
		}
		if route, found := m.homeSessionAliases.peekEntry(time.Now(), boundKey); found {
			if isRealHomeBoundAuthID(sessionRes.matchedLCPAuthID) && route.authID != sessionRes.matchedLCPAuthID {
				pending.End()
				return nil, &Error{Code: "session_auth_unavailable", Message: "Home session route does not match its bound credential", HTTPStatus: http.StatusServiceUnavailable}
			}
			expectedAffinityProvider, sessionRes.matchedLCPAuthID = route.provider, route.authID
			expectedRouteGrant, expectedRouteVersion, verifiedRoute = route.lcpRouteGrant, route.lcpRouteVersion, true
		} else if isRealHomeBoundAuthID(sessionRes.matchedLCPAuthID) {
			pending.End()
			return nil, &Error{Code: "session_auth_unavailable", Message: "Home session route could not be verified", HTTPStatus: http.StatusServiceUnavailable}
		}
	}
	var affinitySelector *SessionAffinitySelector
	m.selectorMu.Lock()
	currentSelector := m.selector
	m.selectorMu.Unlock()
	affinitySelector, _ = currentSelector.(*SessionAffinitySelector)
	selectionModel := sessionMetadataString(opts.Metadata, cliproxyexecutor.SessionAffinityModelMetadataKey)
	if selectionModel == "" {
		selectionModel = authSelectionModelFromOptions(opts, model)
	}
	if selectionModel == "" {
		selectionModel = requestedModel
	}
	isDerivedLCPChild := lcpID != "" && sessionRes.lcpBoundSessionID != "" && sessionRes.lcpBoundSessionID != lcpID
	implicitLCPPin := false
	implicitLCPBoundSessionID := ""
	implicitLCPBoundKey := ""
	if lcpID != "" && isRealHomeBoundAuthID(sessionRes.matchedLCPAuthID) {
		if pinnedAuthID != "" && pinnedAuthID != sessionRes.matchedLCPAuthID {
			pending.End()
			return nil, &Error{Code: "session_auth_unavailable", Message: "pinned credential does not match the bound Home session", HTTPStatus: http.StatusServiceUnavailable}
		}
		if pinnedAuthID == "" && !isAntigravityKeepalive {
			if _, excluded := excludedAuthIDs[sessionRes.matchedLCPAuthID]; excluded {
				allowDerivedBypass := isDerivedLCPChild &&
					!(sessionRes.crossAccount && expectedAffinityProvider == "antigravity") &&
					(affinitySelector == nil || !affinitySelector.rebindNeverForModel(selectionModel))
				if allowDerivedBypass && defaultLCP && routeKey != "" {
					if childRoute, hasChildRoute := m.homeSessionAliases.peekEntry(time.Now(), routeKey); hasChildRoute && childRoute.authID == sessionRes.matchedLCPAuthID {
						allowDerivedBypass = false
					}
				}
				if allowDerivedBypass {
					sessionRes.previousLCPAuthID = sessionRes.matchedLCPAuthID
					sessionRes.matchedLCPAuthID = ""
					if defaultLCP {
						expectedAffinityProvider = ""
						expectedRouteGrant = ""
						expectedRouteVersion = 0
						verifiedRoute = false
					}
				} else {
					pending.End()
					return nil, &Error{Code: "session_auth_unavailable", Message: "bound Home session credential is unavailable", HTTPStatus: http.StatusServiceUnavailable}
				}
			} else {
				implicitLCPPin = true
				implicitLCPBoundSessionID = lcpID
				if sessionRes.lcpBoundSessionID != "" {
					implicitLCPBoundSessionID = sessionRes.lcpBoundSessionID
				}
				implicitLCPBoundKey = routeKey
				if defaultLCP && sessionRes.lcpBoundSessionID != "" {
					implicitLCPBoundKey = homeLCPRouteKey(opts.Metadata, sessionRes.lcpBoundSessionID)
				}
				pinnedAuthID = sessionRes.matchedLCPAuthID
			}
		} else {
			pinnedAuthID = sessionRes.matchedLCPAuthID
			if _, excluded := excludedAuthIDs[pinnedAuthID]; excluded {
				pending.End()
				return nil, &Error{Code: "session_auth_unavailable", Message: "bound Home session credential is unavailable", HTTPStatus: http.StatusServiceUnavailable}
			}
		}
	}
	sessionID, parentSessionID := sessionRes.sessionID, sessionRes.parentSessionID
	if opts.Metadata != nil {
		if sessionID != "" {
			opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey] = sessionID
			opts.Metadata[homeDispatchedCanonicalSessionIDMetadataKey] = sessionID
			if parentSessionID != "" {
				opts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey] = parentSessionID
			} else {
				delete(opts.Metadata, cliproxyexecutor.ParentSessionIDMetadataKey)
			}
		} else {
			delete(opts.Metadata, homeDispatchedCanonicalSessionIDMetadataKey)
		}
	}
	dispatchHeaders := homeDispatchHeadersForSession(ctx, opts.Headers, sessionID)
	if opts.Metadata != nil {
		nodeKind, _ := opts.Metadata[cliproxyexecutor.NodeKindMetadataKey].(string)
		if isFork, _ := opts.Metadata[cliproxyexecutor.IsForkMetadataKey].(bool); isFork {
			nodeKind = "fork"
		}
		if nodeKind = strings.TrimSpace(nodeKind); nodeKind != "" {
			// Keep the caller headers unchanged when adding Home-only lineage metadata.
			dispatchHeaders = dispatchHeaders.Clone()
			if dispatchHeaders == nil {
				dispatchHeaders = make(http.Header)
			}
			dispatchHeaders.Set("X-Node-Kind", nodeKind)
		}
	}
	requestID := stringMetadataValue(opts.Metadata, cliproxyexecutor.RequestIDMetadataKey)
	if requestID == "" {
		requestID = logging.GetRequestID(ctx)
	}
	traceID := stringMetadataValue(opts.Metadata, cliproxyexecutor.TraceIDMetadataKey)
	if traceID == "" {
		traceID = coreusage.TraceIDFromContext(ctx)
	}
	ctx = home.WithSchedulerContext(ctx, home.SchedulerContext{
		EntryProtocol: opts.SourceFormat.String(), Stream: opts.Stream, RequestID: requestID, TraceID: traceID,
		ExecutionSessionID: homeExecutionSessionIDFromMetadata(opts.Metadata),
		RequestedModel:     stringMetadataValue(opts.Metadata, cliproxyexecutor.RequestedModelMetadataKey),
	})
	m.mu.RLock()
	pluginExecutors := m.homePluginExecutors
	m.mu.RUnlock()
	var readyPlugins map[string][]string
	if pluginExecutors != nil {
		readyPlugins = pluginExecutors.HomeExecutorPlugins()
	}
	if readyPlugins == nil {
		readyPlugins = make(map[string][]string)
	}
	ctx = home.WithExecutorPlugins(ctx, readyPlugins)
	if len(sessionRes.sessionAliases) > 0 || len(home.SessionAliasesFromContext(ctx)) > 0 {
		ctx = home.WithSessionAliases(ctx, sessionRes.sessionAliases)
	}
	credentialPolicy := credentialPolicyFromContext(ctx)
	var raw []byte
	var envelope homeDispatchConcurrencyEnvelope
	var baseScope executionregistry.ScopeSpec
	var scope *executionregistry.Scope
	endScope := func() {
		if scope != nil {
			scope.End("local_validation_failed")
			return
		}
		pending.End()
	}
	var initialPinnedErr error
	var locallyExcludedAuthID string
	transientFailoverWithoutRebind := false
	preferInitialCooldownErr := func(fallback error) error {
		if isSchedulerRejectError(fallback) {
			return fallback
		}
		if initialPinnedErr != nil && isHomeDispatchCooldownError(initialPinnedErr) && !isHomeDispatchCooldownError(fallback) {
			return initialPinnedErr
		}
		return fallback
	}
	releaseImplicitLCPPin := func(dispatchErr error) bool {
		if !implicitLCPPin || pinnedAuthID == "" {
			return false
		}
		if sessionRes.crossAccount && expectedAffinityProvider == "antigravity" {
			return false
		}
		if !isHomeImplicitLCPPinUnavailableError(dispatchErr) {
			return false
		}
		if affinitySelector != nil && affinitySelector.rebindNeverForModel(selectionModel) {
			return false
		}
		failedAuthID := pinnedAuthID
		isFork, _ := opts.Metadata[cliproxyexecutor.IsForkMetadataKey].(bool)
		persistentRebind := true
		if affinitySelector != nil && affinitySelector.rebindOnQuotaOnly && !isHomeImplicitLCPPinRebindError(dispatchErr) {
			persistentRebind = false
		}
		if !isFork && !isDerivedLCPChild && persistentRebind {
			if affinitySelector != nil && affinitySelector.matcher != nil && implicitLCPBoundSessionID != "" {
				lcpProvider := sessionMetadataString(opts.Metadata, cliproxyexecutor.SessionAffinityProviderMetadataKey)
				if lcpProvider == "" {
					lcpProvider = homeDefaultLCPProvider
				}
				nsModel := canonicalModelKey(sessionMetadataString(opts.Metadata, cliproxyexecutor.SessionAffinityModelMetadataKey))
				if nsModel == "" {
					nsModel = canonicalModelKey(requestedModel)
				}
				if namespace := affinitySelector.lcpNamespaceForProvider(lcpProvider, nsModel, opts.Metadata); namespace != "" {
					accessGen, _ := opts.Metadata[cliproxyexecutor.LCPAccessGenerationMetadataKey].(uint64)
					affinitySelector.matcher.UnbindSessionBefore(namespace, implicitLCPBoundSessionID, failedAuthID, accessGen)
					if latest, okLatest := affinitySelector.matcher.PeekLatestSessionBindingInNamespace(namespace, implicitLCPBoundSessionID); okLatest && latest.AuthID == failedAuthID {
						return false
					}
					if defaultLCP && implicitLCPBoundKey != "" {
						if _, conflicted := m.homeSessionAliases.releaseLCPRoute(implicitLCPBoundKey, failedAuthID, expectedRouteGrant, expectedRouteVersion, time.Now()); conflicted {
							return false
						}
					}
				}
			} else if defaultLCP && implicitLCPBoundKey != "" {
				if _, conflicted := m.homeSessionAliases.releaseLCPRoute(implicitLCPBoundKey, failedAuthID, expectedRouteGrant, expectedRouteVersion, time.Now()); conflicted {
					return false
				}
			}
		} else if !persistentRebind {
			transientFailoverWithoutRebind = true
		}
		if _, alreadyExcluded := excludedAuthIDs[failedAuthID]; !alreadyExcluded {
			excludedAuthIDs[failedAuthID] = struct{}{}
			excludedAuthIDList = append(excludedAuthIDList, failedAuthID)
		}
		locallyExcludedAuthID = failedAuthID
		initialPinnedErr = dispatchErr
		pinnedAuthID = ""
		implicitLCPPin = false
		sessionRes.previousLCPAuthID = failedAuthID
		sessionRes.matchedLCPAuthID = ""
		if defaultLCP {
			expectedAffinityProvider = ""
			expectedRouteGrant = ""
			expectedRouteVersion = 0
			verifiedRoute = false
		}
		return true
	}

	sentExclusions := true
	for {
		var errRPop error
		sentExclusions = true
		if hierarchyClient, okHierarchy := client.(homeDispatchSessionHierarchyDispatcher); okHierarchy {
			var retryRoundPtr *int
			if retryRound >= 0 {
				retryRoundPtr = &retryRound
			}
			raw, errRPop = hierarchyClient.RPopAuthWithSessionHierarchy(ctx, requestedModel, sessionID, parentSessionID, dispatchHeaders, homeAuthCountFromMetadata(opts.Metadata), credentialPolicy, retryRoundPtr, excludedAuthIDList, pinnedAuthID)
		} else if credentialPolicy == "" {
			if retryRoundClient, okRetryRound := client.(homeDispatchRetryRoundConstraintsDispatcher); okRetryRound {
				raw, errRPop = retryRoundClient.RPopAuthWithRetryRoundConstraints(ctx, requestedModel, sessionID, dispatchHeaders, homeAuthCountFromMetadata(opts.Metadata), retryRound, excludedAuthIDList, pinnedAuthID)
			} else if constrainedClient, okConstraints := client.(homeDispatchConstraintsDispatcher); okConstraints {
				raw, errRPop = constrainedClient.RPopAuthWithConstraints(ctx, requestedModel, sessionID, dispatchHeaders, homeAuthCountFromMetadata(opts.Metadata), excludedAuthIDList, pinnedAuthID)
			} else {
				sentExclusions = false
				raw, errRPop = client.RPopAuth(ctx, requestedModel, sessionID, dispatchHeaders, homeAuthCountFromMetadata(opts.Metadata))
			}
		} else if retryRoundPolicyClient, okRetryRound := client.(homeCredentialPolicyRetryRoundConstraintsDispatcher); okRetryRound {
			raw, errRPop = retryRoundPolicyClient.RPopAuthWithPolicyAndRetryRoundConstraints(ctx, requestedModel, sessionID, dispatchHeaders, homeAuthCountFromMetadata(opts.Metadata), credentialPolicy, retryRound, excludedAuthIDList, pinnedAuthID)
		} else if policyClient, okPolicy := client.(homeCredentialPolicyDispatcher); okPolicy {
			if constrainedClient, okConstraints := client.(homeCredentialPolicyConstraintsDispatcher); okConstraints {
				raw, errRPop = constrainedClient.RPopAuthWithPolicyAndConstraints(ctx, requestedModel, sessionID, dispatchHeaders, homeAuthCountFromMetadata(opts.Metadata), credentialPolicy, excludedAuthIDList, pinnedAuthID)
			} else {
				sentExclusions = false
				raw, errRPop = policyClient.RPopAuthWithPolicy(ctx, requestedModel, sessionID, dispatchHeaders, homeAuthCountFromMetadata(opts.Metadata), credentialPolicy)
			}
		} else {
			pending.End()
			return nil, &Error{Code: "home_unavailable", Message: "home dispatcher does not support credential policies", HTTPStatus: http.StatusServiceUnavailable}
		}
		// ErrDispatchFenced is returned only before sending RPOP. A plan may
		// have fenced the source between admission and the connection probe.
		// Release the pending token before waiting so takeover can proceed.
		if first && errRPop == home.ErrDispatchFenced && bundle.plannedHandoff() {
			first = false
			pending.End()
			next, errNext := m.homeDispatchForRequest(home.WithReconnectStart(ctx, acquisitionStart), true)
			if errNext != nil {
				return nil, errNext
			}
			if next == bundle || next.registry != registry {
				return nil, homeDispatchUnavailable(nil)
			}
			pending, errBegin = next.beginDispatch(decisions)
			if errBegin != nil {
				return nil, errBegin
			}
			bundle = next
			client = next.client
			continue
		}
		first = false
		if errRPop != nil {
			if home.IsAmbiguousDispatchError(errRPop) {
				client.AbortAmbiguousDispatch()
			}
			if errors.Is(errRPop, home.ErrAuthNotFound) {
				errNotFound := &Error{Code: "auth_not_found", Message: errRPop.Error(), HTTPStatus: http.StatusServiceUnavailable}
				if releaseImplicitLCPPin(errNotFound) {
					continue
				}
				pending.End()
				return nil, preferInitialCooldownErr(errNotFound)
			}
			pending.End()
			return nil, preferInitialCooldownErr(&Error{Code: "home_unavailable", Message: errRPop.Error(), Retryable: true, HTTPStatus: http.StatusServiceUnavailable})
		}

		var errEnvelope error
		envelope, errEnvelope = decodeHomeDispatchConcurrencyEnvelope(raw)
		if errEnvelope != nil {
			if envelope.Present {
				client.AbortAmbiguousDispatch()
			}
			pending.End()
			if envelope.Present {
				return nil, invalidHomeConcurrencyResponse("Home returned malformed concurrency tuple")
			}
			return nil, &Error{Code: "invalid_auth", Message: "home returned invalid auth payload", HTTPStatus: http.StatusBadGateway}
		}

		kind := "http"
		if cliproxyexecutor.DownstreamWebsocket(ctx) {
			kind = "websocket"
		} else if opts.Stream {
			kind = "stream"
		}
		baseScope = executionregistry.ScopeSpec{
			RequestID: logging.GetRequestID(ctx),
			Model:     requestedModel,
			Kind:      kind,
			StartedAt: time.Now(),
		}
		if envelope.Present {
			var errInstall error
			scope, errInstall = installHomeConcurrencyScope(registry, pending, envelope.Tuple, baseScope)
			if errInstall != nil {
				client.AbortAmbiguousDispatch()
				pending.End()
				return nil, homeConcurrencyInstallError(errInstall)
			}
		}
		if errHome := decodeHomeDispatchError(raw); errHome != nil {
			if envelope.Present {
				client.AbortAmbiguousDispatch()
				endScope()
				return nil, invalidHomeConcurrencyResponse("Home returned both accounted concurrency and an error")
			}
			if releaseImplicitLCPPin(errHome) {
				continue
			}
			pending.End()
			return nil, preferInitialCooldownErr(errHome)
		}
		break
	}

	var dispatch homeAuthDispatchResponse
	if errUnmarshal := json.Unmarshal(raw, &dispatch); errUnmarshal != nil {
		endScope()
		return nil, &Error{Code: "invalid_auth", Message: "home returned invalid auth payload", HTTPStatus: http.StatusBadGateway}
	}
	auth := dispatch.Auth
	if strings.TrimSpace(auth.ID) == "" {
		// Backward compatibility: older Home instances returned the auth directly.
		if errUnmarshal := json.Unmarshal(raw, &auth); errUnmarshal != nil {
			endScope()
			return nil, &Error{Code: "invalid_auth", Message: "home returned invalid auth payload", HTTPStatus: http.StatusBadGateway}
		}
	}
	observedModel := canonicalHomeDispatchModel(dispatch.Model, requestedModel)
	if envelope.Present {
		observedConcurrencyModel, validModel := validCanonicalHomeConcurrencyModelKey(observedModel)
		if !validModel || envelope.Tuple.Model != observedConcurrencyModel {
			client.AbortAmbiguousDispatch()
			endScope()
			return nil, invalidHomeConcurrencyResponse("Home concurrency model does not match dispatched model")
		}
	}
	if !envelope.Present {
		baseScope.Model = observedModel
	}

	setHomeUserAPIKeyOnGinContext(ctx, dispatch.UserAPIKey)
	if upstreamModel := strings.TrimSpace(dispatch.Model); upstreamModel != "" {
		if auth.Attributes == nil {
			auth.Attributes = make(map[string]string, 3)
		}
		auth.Attributes[homeUpstreamModelAttributeKey] = upstreamModel
	}
	if originalAlias := strings.TrimSpace(dispatch.OriginalAlias); dispatch.ForceMapping && originalAlias != "" {
		if auth.Attributes == nil {
			auth.Attributes = make(map[string]string, 2)
		}
		auth.Attributes[homeForceMappingAttributeKey] = "true"
		auth.Attributes[homeOriginalAliasAttributeKey] = originalAlias
	}
	if strings.TrimSpace(auth.ID) == "" {
		endScope()
		return nil, &Error{Code: "invalid_auth", Message: "home returned auth without id", HTTPStatus: http.StatusBadGateway}
	}
	if _, excluded := excludedAuthIDs[strings.TrimSpace(auth.ID)]; excluded && sentExclusions {
		bundle.ignoresExclusions.Store(true)
	}
	if errContinuation := checkHomeAntigravityContinuation(ctx, auth.Provider, auth.ID); errContinuation != nil {
		endScope()
		return nil, errContinuation
	}
	if locallyExcludedAuthID != "" && strings.TrimSpace(auth.ID) == locallyExcludedAuthID {
		endScope()
		if initialPinnedErr != nil {
			return nil, initialPinnedErr
		}
		return nil, &Error{Code: "auth_unavailable", Message: "home returned an unavailable bound credential", HTTPStatus: http.StatusServiceUnavailable}
	}
	if pinnedAuthID != "" && strings.TrimSpace(auth.ID) != pinnedAuthID {
		endScope()
		if isAntigravityKeepalive {
			return nil, &Error{Code: "auth_not_found", Message: "keepalive dispatch auth does not match bound session auth", HTTPStatus: http.StatusServiceUnavailable}
		}
		return nil, &Error{Code: "auth_not_found", Message: "home returned an auth that does not match the pinned credential", HTTPStatus: http.StatusServiceUnavailable}
	}
	if errIdentity := verifyAccountedHomeConcurrencyIdentity(envelope.Tuple, &auth, dispatch.AuthIndex); errIdentity != nil {
		endScope()
		return nil, errIdentity
	}
	logicalProvider := strings.ToLower(strings.TrimSpace(auth.Provider))
	if lcpID != "" && expectedAffinityProvider != "" && canonicalLCPProvider(logicalProvider) != expectedAffinityProvider {
		endScope()
		return nil, &Error{Code: "session_auth_unavailable", Message: "Home returned a provider outside the session affinity namespace", HTTPStatus: http.StatusServiceUnavailable}
	}
	if logicalProvider == copilot.Provider && dispatch.CopilotCatalog != nil {
		base, _ := auth.Metadata["base_url"].(string)
		auth.CopilotCatalog = dispatch.CopilotCatalog.Restore(auth.ID, base, thinking.ParseSuffix(observedModel).ModelName, time.Now())
		if auth.CopilotCatalog == nil {
			auth.CopilotCatalog = copilot.UnavailableCatalog
		}
	}
	if decisions {
		info := dispatch.ModelInfo
		// Older Home versions confirm Copilot Decisions with matching model info alone.
		confirmed := logicalProvider == copilot.Provider
		if info != nil && info.SupportsDecisions != nil {
			confirmed = *info.SupportsDecisions
		}
		if !confirmed || info == nil || info.ID != canonicalModelKey(dispatch.Model) {
			endScope()
			return nil, &Error{Code: "unsupported_endpoint", Message: "Home did not confirm Decisions for the selected model. Update CLIProxyAPIHome.", HTTPStatus: http.StatusBadGateway}
		}
	}
	executorKey := executorKeyFromAuth(&auth)
	if logicalProvider == "" || executorKey == "" {
		endScope()
		return nil, &Error{Code: "invalid_auth", Message: "home returned auth without provider", HTTPStatus: http.StatusBadGateway}
	}

	homeAuthIndex := strings.TrimSpace(dispatch.AuthIndex)
	if homeAuthIndex != "" {
		auth.Index = homeAuthIndex
		auth.indexAssigned = true
	} else {
		auth.EnsureIndex()
	}

	authExecutor, okExecutor := m.Executor(executorKey)
	if !okExecutor && auth.Attributes != nil && strings.TrimSpace(auth.Attributes["base_url"]) != "" {
		authExecutor, okExecutor = m.Executor("openai-compatibility")
	}
	executor := authExecutor
	executorPlugin := strings.TrimSpace(dispatch.ExecutorPlugin)
	if executorPlugin != "" {
		if isAuthDisabled(&auth) || strings.TrimSpace(dispatch.Model) == "" {
			endScope()
			return nil, &Error{Code: "invalid_auth", Message: "home plugin dispatch requires an enabled auth and an upstream model", HTTPStatus: http.StatusBadGateway}
		}
		var errPlugin error
		if pluginExecutors == nil {
			errPlugin = fmt.Errorf("plugin executor %q is unavailable: plugin host is not configured", executorPlugin)
		} else {
			executor, errPlugin = pluginExecutors.ResolveHomePluginExecutor(executorPlugin, logicalProvider)
			if errPlugin == nil && executor == nil {
				errPlugin = fmt.Errorf("plugin executor %q is unavailable", executorPlugin)
			}
		}
		if errPlugin != nil {
			endScope()
			return nil, &Error{Code: ErrorCodeHomeExecutorPluginUnavailable, Message: errPlugin.Error(), HTTPStatus: http.StatusServiceUnavailable}
		}
	} else if !okExecutor {
		endScope()
		return nil, &Error{Code: "executor_not_found", Message: "executor not registered", HTTPStatus: http.StatusBadGateway}
	}
	if scope == nil {
		var errInstall error
		scope, errInstall = installHomeConcurrencyScope(registry, pending, homeConcurrencyTuple{}, executionregistry.ScopeSpec{
			RequestID:    baseScope.RequestID,
			CredentialID: strings.TrimSpace(auth.ID),
			Model:        baseScope.Model,
			Kind:         baseScope.Kind,
			StartedAt:    baseScope.StartedAt,
		})
		if errInstall != nil {
			client.AbortAmbiguousDispatch()
			pending.End()
			return nil, homeConcurrencyInstallError(errInstall)
		}
	}

	selection, errSelection := newHomeDispatchSelection(auth.Clone(), executor, logicalProvider, scope)
	if errSelection != nil {
		endScope()
		return nil, &Error{Code: "home_unavailable", Message: "home execution registry unavailable", Retryable: true, HTTPStatus: http.StatusServiceUnavailable}
	}
	selection.ExecutorPlugin = executorPlugin
	selection.authExecutor = authExecutor
	selection.modelInfo = dispatch.ModelInfo.registryModelInfo()
	if dispatch.ModelInfo != nil {
		selection.configurationUpdateSupport = dispatch.ModelInfo.SupportConfigurationUpdate
	}
	if pinnedAuthID == "" && dispatch.RequestRetry != nil && *dispatch.RequestRetry >= 0 {
		selection.requestRetry = *dispatch.RequestRetry
		selection.hasRequestRetry = true
	}
	if envelope.Present {
		selection.accountedModel = envelope.Tuple.Model
	}
	if executionSessionID := homeExecutionSessionIDFromMetadata(opts.Metadata); executionSessionID != "" && cliproxyexecutor.DownstreamWebsocket(ctx) {
		if errEnd := m.endMismatchedHomeSessionSelections(ctx, executionSessionID, strings.TrimSpace(auth.ID), requestedModel, true); errEnd != nil {
			selection.End("target_change_release_failed")
			return nil, errEnd
		}
	}
	var claimedRouteVersion uint64
	var claimedRouteGrant string
	if defaultLCP && !transientFailoverWithoutRebind {
		cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
		grant := homeLCPRouteGrant(&auth)
		if verifiedRoute && expectedRouteGrant != grant {
			selection.End("home_lcp_route_conflict")
			return nil, &Error{Code: "session_auth_unavailable", Message: "Home session route changed during dispatch", HTTPStatus: http.StatusServiceUnavailable}
		}
		version, claimed := m.homeSessionAliases.claimLCPRoute(routeKey, canonicalLCPProvider(logicalProvider), strings.TrimSpace(auth.ID), grant, homeSessionAliasTTL(cfg), time.Now())
		if !claimed {
			selection.End("home_lcp_route_conflict")
			return nil, &Error{Code: "session_auth_unavailable", Message: "Home session route changed during dispatch", HTTPStatus: http.StatusServiceUnavailable}
		}
		claimedRouteVersion = version
		claimedRouteGrant = grant
	}
	selection.SelectionID = strings.TrimSpace(dispatch.SelectionID)
	selection.CanonicalSessionID = sessionID
	selection.ParentSessionID = parentSessionID
	if lcpSessionID := sessionMetadataString(opts.Metadata, cliproxyexecutor.LCPAffinitySessionIDMetadataKey); lcpSessionID != "" {
		selection.lcpAffinitySessionID = lcpSessionID
		selection.sessionAffinityProvider = sessionMetadataString(opts.Metadata, cliproxyexecutor.SessionAffinityProviderMetadataKey)
		selection.sessionAffinityCallerScope = sessionMetadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
		selection.sessionAffinityModel = sessionMetadataString(opts.Metadata, cliproxyexecutor.SessionAffinityModelMetadataKey)
		selection.lcpAccessGeneration, _ = opts.Metadata[cliproxyexecutor.LCPAccessGenerationMetadataKey].(uint64)
		selection.lcpRouteVersion = claimedRouteVersion
		selection.lcpRouteGrant = claimedRouteGrant
		selection.lcpSkipOnResultTouch = transientFailoverWithoutRebind
		selection.isLCPFork, _ = opts.Metadata[cliproxyexecutor.IsForkMetadataKey].(bool)
		selection.isLCPCompaction, _ = opts.Metadata[cliproxyexecutor.IsCompactionMetadataKey].(bool)
		selection.lcpNodeKind = sessionMetadataString(opts.Metadata, cliproxyexecutor.NodeKindMetadataKey)
	}
	crossAccount := sessionRes.crossAccount || isCrossAccountFailoverMetadata(opts.Metadata)
	priorLCPAuthID := sessionRes.matchedLCPAuthID
	if priorLCPAuthID == "" {
		priorLCPAuthID = sessionRes.previousLCPAuthID
	}
	if !crossAccount && priorLCPAuthID != "" && priorLCPAuthID != "home-pending" && strings.TrimSpace(auth.ID) != priorLCPAuthID {
		crossAccount = true
	}
	if crossAccount {
		selection.crossAccount = true
		if opts.Metadata != nil {
			opts.Metadata[cliproxyexecutor.CrossAccountFailoverMetadataKey] = true
		}
	}
	if selection.lcpAffinitySessionID != "" {
		selection.lcpPreserveCrossAccountPin = crossAccount && canonicalLCPProvider(logicalProvider) == "antigravity"
	}
	return selection, nil
}

func isHomeImplicitLCPPinUnavailableError(err error) bool {
	if err == nil || isSchedulerRejectError(err) {
		return false
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil {
		switch strings.ToLower(strings.TrimSpace(authErr.Code)) {
		case "model_cooldown", "auth_not_found", "auth_unavailable":
			return true
		}
	}
	return false
}

func isHomeImplicitLCPPinRebindError(err error) bool {
	if err == nil || isSchedulerRejectError(err) {
		return false
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil {
		switch strings.ToLower(strings.TrimSpace(authErr.Code)) {
		case "model_cooldown", "auth_not_found":
			return true
		}
	}
	return shouldRebindSessionAffinityOnError(resultErrorFromError(err))
}

func isHomeDispatchCooldownError(err error) bool {
	if err == nil {
		return false
	}
	var cooldown *homeDispatchRetryAfterError
	if errors.As(err, &cooldown) && cooldown != nil {
		return true
	}
	var authErr *Error
	return errors.As(err, &authErr) && authErr != nil && strings.EqualFold(strings.TrimSpace(authErr.Code), "model_cooldown")
}

func homeRetryRoundFromMetadata(metadata map[string]any) int {
	if metadata == nil {
		return 0
	}
	switch value := metadata[homeRetryRoundMetadataKey].(type) {
	case int:
		if value > 0 {
			return value
		}
	case int64:
		if value > 0 {
			return int(value)
		}
	case float64:
		if value > 0 && value == float64(int(value)) {
			return int(value)
		}
	}
	return 0
}

func requestedModelFromMetadata(metadata map[string]any, fallback string) string {
	if metadata != nil {
		if v, ok := metadata[cliproxyexecutor.RequestedModelMetadataKey]; ok {
			switch typed := v.(type) {
			case string:
				if trimmed := strings.TrimSpace(typed); trimmed != "" {
					return trimmed
				}
			case []byte:
				if trimmed := strings.TrimSpace(string(typed)); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	fallback = strings.TrimSpace(fallback)
	if fallback == "" {
		return "unknown"
	}
	return fallback
}

func (m *Manager) findAllAntigravityCreditsCandidateAuths(ctx context.Context, routeModel string, opts cliproxyexecutor.Options) ([]creditsCandidateEntry, error) {
	if m == nil || !m.localExecutionAllowed() {
		return nil, nil
	}
	pinnedAuthID := pinnedAuthIDFromMetadata(opts.Metadata)
	selectionModel := authSelectionModelFromOptions(opts, routeModel)
	selectionModelKey := canonicalModelKey(selectionModel)
	routeModelKey := canonicalModelKey(routeModel)
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	registryRef := registry.GetGlobalRegistry()
	now := time.Now()
	refusedAuths := requestRefusedAuthsFromContext(ctx)
	attempts := requestAttemptedAuthsFromContext(ctx)
	// When credential ownership is locked (bound request material such as
	// continuation/keepalive, or explicit tracking without ordinary failover),
	// a post-failure credits attempt may only reuse the sole credential already
	// attempted by this request.
	if attempts != nil && !attempts.ordinaryFailoverAllowed() {
		attemptedID := attempts.soleID()
		_, refused := refusedAuths[attemptedID]
		if attemptedID == "" || refused || (pinnedAuthID != "" && pinnedAuthID != attemptedID) {
			return nil, nil
		}
		pinnedAuthID = attemptedID
	}
	var preferredAuthID string
	affinity, _ := m.Selector().(*SessionAffinitySelector)
	if affinity != nil {
		if affinity.rebindNeverForModel(selectionModel) {
			if boundAuthID, present := affinity.peekRequestBinding([]string{"antigravity"}, selectionModel, opts); present {
				if boundAuthID == "" || (pinnedAuthID != "" && pinnedAuthID != boundAuthID) {
					return nil, nil
				}
				pinnedAuthID = boundAuthID
			}
		} else if pinnedAuthID == "" {
			if boundAuthID, present := affinity.peekRequestBinding([]string{"antigravity"}, selectionModel, opts); present && boundAuthID != "" {
				preferredAuthID = boundAuthID
			}
		}
	}
	var candidates []creditsCandidateEntry
	m.mu.RLock()
	if currentAffinity, _ := m.selector.(*SessionAffinitySelector); currentAffinity != affinity {
		m.mu.RUnlock()
		return nil, nil
	}
	for _, auth := range m.auths {
		if hasActiveAntigravityCredentialLockout(auth, now) {
			continue
		}
		if _, refused := refusedAuths[auth.ID]; refused {
			continue
		}
		if pinnedAuthID != "" && auth.ID != pinnedAuthID {
			continue
		}
		// Requests carrying historical thought signatures may fail over across
		// healthy pool credentials (where foreign signatures are scrubbed), but
		// post-failure credits fallback must only consider credentials that
		// actually executed a business upstream attempt for this request.
		if attempts != nil && attempts.hasSignedRequestMaterial() && !attempts.hasExecuted(auth.ID) {
			continue
		}
		if !eligibility.allows(auth, selectionModel) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
			continue
		}
		if selectionModelKey != "" && !m.authSupportsRouteModel(registryRef, auth, selectionModel) {
			continue
		}
		if routeModelKey != "" && !sameCanonicalModelKey(routeModelKey, selectionModelKey) && !m.authSupportsRouteModel(registryRef, auth, routeModel) {
			continue
		}
		targetModel := m.selectionModelKeyForAuth(auth, routeModel)
		if !IsAntigravityAnthropicModel(targetModel) {
			continue
		}
		providerKey := executorKeyFromAuth(auth)
		executor, ok := m.executorLocked(providerKey)
		if !ok {
			continue
		}
		candidates = append(candidates, creditsCandidateEntry{
			auth:        auth.Clone(),
			executor:    executor,
			provider:    providerKey,
			targetModel: targetModel,
		})
	}
	m.mu.RUnlock()

	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	var known []creditsCandidateEntry
	var unknown []creditsCandidateEntry
	for _, candidate := range candidates {
		if !antigravityCreditsAllowsCandidateModel(ctx, candidate.auth, routeModel, candidate.targetModel, opts, cfg, now) {
			continue
		}
		if attempts != nil && attempts.hasSignedRequestMaterial() && !attempts.hasCreditsEligible(candidate.auth.ID) {
			continue
		}
		if attempts != nil && attempts.ordinaryFailoverAllowed() &&
			!attempts.hasCreditsEligible(candidate.auth.ID) &&
			!antigravityCreditsHasActiveBypassableCooldown(ctx, candidate.auth, routeModel, candidate.targetModel, opts, cfg, now) {
			continue
		}
		hint, okHint, errHint := GetAntigravityCreditsHintForAuthRequired(ctx, candidate.auth)
		if errHint != nil {
			return nil, antigravityCreditsKVUnavailableError(errHint)
		}
		if okHint && hint.Known {
			if !hint.Available {
				if IsAntigravityCreditsHintFresh(hint, now) {
					continue
				}
				unknown = append(unknown, candidate)
				continue
			}
			known = append(known, candidate)
			continue
		}
		unknown = append(unknown, candidate)
	}
	sort.Slice(known, func(i, j int) bool {
		return known[i].auth.ID < known[j].auth.ID
	})
	sort.Slice(unknown, func(i, j int) bool {
		return unknown[i].auth.ID < unknown[j].auth.ID
	})
	ordered := append(known, unknown...)
	if preferredAuthID != "" {
		for i := range ordered {
			if ordered[i].auth.ID == preferredAuthID {
				if i > 0 {
					preferred := ordered[i]
					copy(ordered[1:i+1], ordered[0:i])
					ordered[0] = preferred
				}
				break
			}
		}
	}
	return ordered, nil
}

type creditsCandidateEntry struct {
	auth        *Auth
	executor    ProviderExecutor
	provider    string
	targetModel string
}

func hasAntigravityProvider(providers []string) bool {
	for _, p := range providers {
		if strings.EqualFold(strings.TrimSpace(p), "antigravity") {
			return true
		}
	}
	return false
}

func mayRouteAntigravityKeepalive(providers []string) bool {
	if len(providers) == 0 {
		return true
	}
	for _, p := range providers {
		trimmed := strings.TrimSpace(p)
		if strings.EqualFold(trimmed, "home") || canonicalSchedulingProvider(trimmed) == "antigravity" {
			return true
		}
	}
	return false
}

const antigravityCreditsShortCooldownThreshold = 5 * time.Minute

type antigravityPolicyStopKind uint8

const (
	antigravityPolicyStopNone antigravityPolicyStopKind = iota
	antigravityPolicyStopRequestOnly
	antigravityPolicyStopTOS
)

// isTypedTOSViolationError reports whether err carries a trusted typed
// tos_violation stop marker regardless of provider.
func isTypedTOSViolationError(err error) bool {
	if err == nil {
		return false
	}
	if statusCodeFromError(err) != http.StatusForbidden {
		return false
	}
	type tosViolationMarker interface {
		IsTerminalTOSViolation() bool
	}
	var marker tosViolationMarker
	if errors.As(err, &marker) && marker != nil && marker.IsTerminalTOSViolation() {
		return true
	}
	return isTOSViolationResultError(resultErrorFromError(err))
}

// IsTOSViolationError reports whether err represents a terminal Antigravity TOS_VIOLATION.
func IsTOSViolationError(err error) bool {
	return isTOSViolationError(err)
}

// ParseStructuredTOSViolationBody reports whether body is valid JSON carrying a
// typed google.rpc.ErrorInfo detail with a TOS_VIOLATION reason, returning any
// extracted operator-facing appeal URL and link text.
func ParseStructuredTOSViolationBody(body []byte) (bool, string, string) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return false, "", ""
	}
	matched := false
	appealURL := ""
	appealURLText := ""
	antigravity.VisitGoogleRPCErrorInfo(trimmed, func(info antigravity.GoogleRPCErrorInfo) {
		if info.Untyped || !antigravity.IsTOSViolationReason(info.Reason) {
			return
		}
		matched = true
		if appealURL == "" {
			if urlVal := strings.TrimSpace(info.Metadata.Get("appeal_url").Str); urlVal != "" {
				appealURL = strings.Clone(urlVal)
			}
		}
		if appealURLText == "" {
			if textVal := strings.TrimSpace(info.Metadata.Get("appeal_url_link_text").Str); textVal != "" {
				appealURLText = strings.Clone(textVal)
			}
		}
	})
	return matched, appealURL, appealURLText
}

// TOSAppealMetadata extracts operator-facing TOS appeal metadata from typed
// executor errors, core auth errors, or structured Google RPC ErrorInfo bodies.
func TOSAppealMetadata(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	appealURL := ""
	appealURLText := ""
	type tosMetadataProvider interface {
		TOSAppealMetadata() map[string]string
	}
	var tmp tosMetadataProvider
	if errors.As(err, &tmp) && tmp != nil {
		if meta := tmp.TOSAppealMetadata(); len(meta) > 0 {
			appealURL = strings.TrimSpace(meta[antigravityTOSAppealURLMetaKey])
			appealURLText = strings.TrimSpace(meta[antigravityTOSAppealTextMetaKey])
		}
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil && len(authErr.Metadata) > 0 {
		if appealURL == "" {
			appealURL = strings.TrimSpace(authErr.Metadata[antigravityTOSAppealURLMetaKey])
		}
		if appealURLText == "" {
			appealURLText = strings.TrimSpace(authErr.Metadata[antigravityTOSAppealTextMetaKey])
		}
	}
	if appealURL == "" || appealURLText == "" {
		if body := antigravityGoogleRPCErrorBodyFromError(err); body != "" {
			if matched, bodyURL, bodyText := ParseStructuredTOSViolationBody([]byte(body)); matched {
				if appealURL == "" {
					appealURL = bodyURL
				}
				if appealURLText == "" {
					appealURLText = bodyText
				}
			}
		}
	}
	return appealURL, appealURLText
}

func isTOSViolationError(err error) bool {
	return isTOSViolationErrorForProvider("", err)
}

func isTOSViolationErrorForProvider(provider string, err error) bool {
	if err == nil {
		return false
	}
	if isTypedTOSViolationError(err) {
		return true
	}
	effectiveProvider := strings.TrimSpace(provider)
	if effectiveProvider == "" {
		effectiveProvider = attemptProviderFromError(err)
	}
	if !isAntigravityProvider(effectiveProvider) {
		return false
	}
	if statusCodeFromError(err) != http.StatusForbidden {
		return false
	}
	return classifyAntigravityPolicyStopFromBody(antigravityGoogleRPCErrorBodyFromError(err)) == antigravityPolicyStopTOS
}

// unwrapGoogleRPCErrorObjectString unwraps single-element JSON array wrappers
// (e.g. [{"error": {...}}]) frequently returned by Google streaming RPC
// endpoints so error parsers can query "error.*" fields uniformly.
func unwrapGoogleRPCErrorObjectString(body string) string {
	trimmed := strings.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return body
	}
	first := ojson.Get(trimmed, "0")
	if first.Exists() && first.IsObject() && first.Raw != "" && ojson.Valid(first.Raw) {
		return first.Raw
	}
	return body
}

func isAntigravityProvider(provider string) bool {
	return strings.EqualFold(strings.TrimSpace(provider), "antigravity")
}

// antigravityGoogleRPCErrorBodyFromError extracts the underlying Google RPC
// JSON object from err, honoring ResponseBody providers, wrapped causes, and
// Antigravity project-discovery error prefixes before parsing ErrorInfo details.
func antigravityGoogleRPCErrorBodyFromError(err error) string {
	if err == nil {
		return ""
	}
	type responseBodyProvider interface {
		ResponseBody() []byte
	}
	var rbp responseBodyProvider
	if errors.As(err, &rbp) && rbp != nil {
		if body := unwrapGoogleRPCErrorObjectString(strings.TrimSpace(string(rbp.ResponseBody()))); ojson.Valid(body) {
			return body
		}
	}
	candidates := []string{strings.TrimSpace(extractErrorBody(err))}
	for inner := errors.Unwrap(err); inner != nil; inner = errors.Unwrap(inner) {
		candidates = append(candidates, strings.TrimSpace(inner.Error()))
	}
	const missingProjectPrefix = "antigravity auth missing project_id:"
	for _, raw := range candidates {
		if raw == "" {
			continue
		}
		if unwrapped := unwrapGoogleRPCErrorObjectString(raw); ojson.Valid(unwrapped) {
			return unwrapped
		}
		if strings.HasPrefix(raw, missingProjectPrefix) {
			trimmed := strings.TrimSpace(strings.TrimPrefix(raw, missingProjectPrefix))
			if unwrapped := unwrapGoogleRPCErrorObjectString(trimmed); ojson.Valid(unwrapped) {
				return unwrapped
			}
		}
	}
	return ""
}

func classifyAntigravityPolicyStopFromBody(body string) antigravityPolicyStopKind {
	if !ojson.Valid(body) {
		return antigravityPolicyStopNone
	}
	kind := antigravityPolicyStopNone
	for _, detailsPath := range []string{"error.details", "response.error.details"} {
		details := ojson.Get(body, detailsPath)
		if !details.Exists() || !details.IsArray() {
			continue
		}
		details.ForEach(func(_, detail ojson.Result) bool {
			detailType := strings.TrimSpace(detail.Get("@type").String())
			if detailType != "type.googleapis.com/google.rpc.ErrorInfo" {
				return true
			}
			reason := strings.ToUpper(strings.TrimSpace(detail.Get("reason").String()))
			if antigravity.IsTOSViolationReason(reason) {
				kind = antigravityPolicyStopTOS
				return false
			}
			switch reason {
			case "UNSUPPORTED_CLIENT",
				"AI_POLICY_REQUIRED",
				"AI_POLICY_SOFT_BLOCK_BANNER",
				"AI_POLICY_SOFT_BLOCK_CLI":
				if kind == antigravityPolicyStopNone {
					kind = antigravityPolicyStopRequestOnly
				}
				return true
			default:
				return true
			}
		})
		if kind == antigravityPolicyStopTOS {
			return kind
		}
	}
	return kind
}

// IsAntigravityTOSPoolPauseError reports whether err represents the local
// protective pause applied while the Antigravity pool is paused after a TOS_VIOLATION.
func IsAntigravityTOSPoolPauseError(err error) bool {
	return isAntigravityTOSPoolPauseError(err)
}

func isAntigravityTOSPoolPauseError(err error) bool {
	if err == nil {
		return false
	}
	type antigravityTOSPoolPauseMarker interface {
		IsAntigravityTOSPoolPaused() bool
	}
	var marker antigravityTOSPoolPauseMarker
	if errors.As(err, &marker) && marker != nil && marker.IsAntigravityTOSPoolPaused() {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(errorCodeFromError(err)), ErrorCodeAntigravityTOSPoolPaused)
}

// classifyAntigravityPolicyStopForProvider classifies trusted typed TOS and
// pool-pause markers globally and strictly scopes raw body-based TOS/policy
// matching to Antigravity attempts with Google RPC ErrorInfo details.
func classifyAntigravityPolicyStopForProvider(provider string, err error) antigravityPolicyStopKind {
	if err == nil {
		return antigravityPolicyStopNone
	}
	if isTypedTOSViolationError(err) {
		return antigravityPolicyStopTOS
	}
	if isAntigravityTOSPoolPauseError(err) {
		return antigravityPolicyStopRequestOnly
	}
	effectiveProvider := strings.TrimSpace(provider)
	if effectiveProvider == "" {
		effectiveProvider = attemptProviderFromError(err)
	}
	if !isAntigravityProvider(effectiveProvider) {
		return antigravityPolicyStopNone
	}
	if kind := classifyAntigravityPolicyStopFromBody(antigravityGoogleRPCErrorBodyFromError(err)); kind != antigravityPolicyStopNone {
		if kind == antigravityPolicyStopTOS && statusCodeFromError(err) != http.StatusForbidden {
			kind = antigravityPolicyStopNone
		}
		if kind != antigravityPolicyStopNone {
			return kind
		}
	}
	if isRequestStopError(err) && isRequestScopedError(err) && !isCredentialScopedError(err) {
		return antigravityPolicyStopRequestOnly
	}
	return antigravityPolicyStopNone
}

// isAntigravityRequestTerminalPolicyError reports whether err carries a
// Google RPC ErrorInfo detail with a request/pool-terminal Antigravity
// policy/client error reason that must stop immediately without fanning out
// across healthy sibling credentials.
func isAntigravityRequestTerminalPolicyError(err error) bool {
	if err == nil {
		return false
	}
	if isAntigravityTOSPoolPauseError(err) {
		return true
	}
	return classifyAntigravityPolicyStopFromBody(antigravityGoogleRPCErrorBodyFromError(err)) != antigravityPolicyStopNone
}

// isAntigravityRequestTerminalPolicyErrorForProvider scopes raw body-based
// Antigravity policy classification strictly to Antigravity attempts so
// unrelated providers cannot trigger Antigravity terminal stops.
func isAntigravityRequestTerminalPolicyErrorForProvider(provider string, err error) bool {
	if err == nil {
		return false
	}
	if isAntigravityTOSPoolPauseError(err) {
		return true
	}
	if strings.TrimSpace(provider) == "" {
		provider = attemptProviderFromError(err)
	}
	if !isAntigravityProvider(provider) {
		return false
	}
	return isAntigravityRequestTerminalPolicyError(err)
}

// canRequestScopedContinueOverrideAntigravityStop reports whether err is an
// Antigravity 403 VALIDATION_REQUIRED error that an operator-configured
// request-scoped continue/continue-and-cooldown rule may override for failover.
// Built-in policy stops (TOS_VIOLATION, UNSUPPORTED_CLIENT, AI_POLICY_*,
// pool pause), explicit requestStopError wrappers, request-only stops, and
// higher-priority non-validation strict denials remain non-overridable.
func canRequestScopedContinueOverrideAntigravityStop(provider string, err error) bool {
	if err == nil {
		return false
	}
	effectiveProvider := strings.TrimSpace(provider)
	if effectiveProvider == "" {
		effectiveProvider = attemptProviderFromError(err)
	}
	if !isAntigravityProvider(effectiveProvider) {
		return false
	}
	if classifyAntigravityPolicyStopForProvider(effectiveProvider, err) != antigravityPolicyStopNone ||
		isTOSViolationErrorForProvider(effectiveProvider, err) {
		return false
	}
	if !isAntigravityValidationRequiredError(err) {
		return false
	}
	if (isRequestScopedError(err) && !isCredentialScopedError(err)) || isAntigravityCredentialReplayError(err) {
		return false
	}
	var wrappedStop requestStopError
	if errors.As(err, &wrappedStop) {
		return false
	}
	rawErr := err
	for {
		var cont requestScopedContinueError
		if errors.As(rawErr, &cont) && cont.error != nil {
			rawErr = cont.error
			continue
		}
		break
	}
	// When an executor attached an explicit requestStop marker (for example on a
	// redacted OAuth 403 that also carried AI_POLICY_REQUIRED or another strict
	// denial), only allow continue-rule override when the executor explicitly
	// classified the error as pure validation_required.
	if isRequestStopError(rawErr) && !strings.EqualFold(strings.TrimSpace(errorCodeFromError(rawErr)), "validation_required") {
		return false
	}
	if antigravityErrorHasNonValidationStrictDenial(err) {
		return false
	}
	body := antigravityGoogleRPCErrorBodyFromError(err)
	if rpcErr, hasRPC := antigravity.ParseGoogleInBandRPCError([]byte(body)); hasRPC && rpcErr.HasStrictDenial &&
		!strings.EqualFold(strings.TrimSpace(rpcErr.StrictDenialReason), "VALIDATION_REQUIRED") {
		return false
	}
	return true
}

// antigravityErrorHasNonValidationStrictDenial scans every Google RPC ErrorInfo
// detail across the full raw error payload (including top-level details and
// multi-object JSON arrays) so mixed policy/TOS/account denials can never be
// overridden by a VALIDATION_REQUIRED continue rule regardless of ordering.
func antigravityErrorHasNonValidationStrictDenial(err error) bool {
	if err == nil {
		return false
	}
	const missingProjectPrefix = "antigravity auth missing project_id:"
	var candidates []string
	appendCandidate := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		candidates = append(candidates, trimmed)
		if strings.HasPrefix(trimmed, missingProjectPrefix) {
			if after := strings.TrimSpace(strings.TrimPrefix(trimmed, missingProjectPrefix)); after != "" {
				candidates = append(candidates, after)
			}
		}
	}
	type responseBodyProvider interface {
		ResponseBody() []byte
	}
	var rbp responseBodyProvider
	if errors.As(err, &rbp) && rbp != nil {
		appendCandidate(string(rbp.ResponseBody()))
	}
	appendCandidate(extractErrorBody(err))
	for inner := errors.Unwrap(err); inner != nil; inner = errors.Unwrap(inner) {
		appendCandidate(inner.Error())
	}
	found := false
	for _, candidate := range candidates {
		antigravity.VisitGoogleRPCErrorInfo([]byte(candidate), func(info antigravity.GoogleRPCErrorInfo) {
			reason := strings.ToUpper(strings.TrimSpace(info.Reason))
			if reason == "" || reason == "VALIDATION_REQUIRED" {
				return
			}
			if antigravity.IsStrictAICodeDenialReason(reason) {
				found = true
			}
		})
		if found {
			return true
		}
	}
	return false
}

func isAntigravityTerminalPolicyStopError(provider string, err error) bool {
	if classifyAntigravityPolicyStopForProvider(provider, err) != antigravityPolicyStopNone {
		return true
	}
	if strings.TrimSpace(provider) == "" {
		provider = attemptProviderFromError(err)
	}
	if !isAntigravityProvider(provider) || err == nil || isCloudflareChallengeError(err) {
		return false
	}
	if IsRequestScopedContinueError(err) && canRequestScopedContinueOverrideAntigravityStop(provider, err) {
		return false
	}
	// Keep explicit upstream denials terminal without classifying an ordinary
	// timeout, capacity error, or short rate limit as an account refusal.
	status := statusCodeFromError(err)
	body := antigravityGoogleRPCErrorBodyFromError(err)
	rpcErr, hasRPC := antigravity.ParseGoogleInBandRPCError([]byte(body))
	if hasRPC && rpcErr.HasStrictDenial && (status != http.StatusUnauthorized || rpcErr.StrictDenialReason != "ACCESS_TOKEN_EXPIRED") {
		return true
	}
	switch status {
	case http.StatusForbidden:
		if strings.EqualFold(strings.TrimSpace(errorCodeFromError(err)), ErrorCodeAntigravityAICodeScopeMissing) {
			return false
		}
		return true
	case http.StatusUnauthorized:
		if isAntigravityRevokedGrantError(err) {
			return false
		}
		return isTerminalUnauthorizedError(err)
	case http.StatusBadRequest:
		return hasRPC && rpcErr.IsScopeInsufficientForHTTPStatus(status)
	default:
		return false
	}
}

// IsAntigravityValidationRequiredError reports whether err is a 403 VALIDATION_REQUIRED challenge.
func IsAntigravityValidationRequiredError(err error) bool {
	return isAntigravityValidationRequiredError(err)
}

func isAntigravityValidationRequiredError(err error) bool {
	if err == nil {
		return false
	}
	status := statusCodeFromError(err)
	if status != 0 && status != http.StatusForbidden {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(errorCodeFromError(err)), "validation_required") {
		return true
	}
	if status != http.StatusForbidden {
		return false
	}
	body := unwrapGoogleRPCErrorObjectString(strings.TrimSpace(extractErrorBody(err)))
	if ojson.Valid(body) {
		var matched, hasOtherReason bool
		for _, detailsPath := range []string{"error.details", "details", "response.error.details"} {
			ojson.Get(body, detailsPath).ForEach(func(_, detail ojson.Result) bool {
				reason := strings.TrimSpace(detail.Get("reason").String())
				if strings.EqualFold(reason, "VALIDATION_REQUIRED") {
					matched = true
					return false
				}
				if reason != "" {
					hasOtherReason = true
				}
				return true
			})
			if matched {
				return true
			}
		}
		for _, path := range []string{"error.code", "error.type", "error.status", "code", "type", "status", "response.error.code", "response.error.type", "response.error.status"} {
			if strings.EqualFold(strings.TrimSpace(ojson.Get(body, path).String()), "VALIDATION_REQUIRED") {
				return true
			}
		}
		if !hasOtherReason {
			for _, path := range []string{"error.message", "message", "response.error.message"} {
				if strings.Contains(strings.ToUpper(ojson.Get(body, path).String()), "VALIDATION_REQUIRED") {
					return true
				}
			}
		}
		return false
	}
	return strings.Contains(strings.ToUpper(body), "VALIDATION_REQUIRED")
}

func looksLikeHTMLErrorBody(lowerBody string) bool {
	trimmed := strings.TrimSpace(lowerBody)
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "<") && (strings.Contains(trimmed, "<!doctype") || strings.Contains(trimmed, "<html") || strings.Contains(trimmed, "<head") || strings.Contains(trimmed, "<body") || strings.Contains(trimmed, "<title")) {
		return true
	}
	return strings.Contains(trimmed, "<!doctype html") || strings.Contains(trimmed, "<html")
}

var (
	reAntigravityTextRetryDuration = regexp.MustCompile(`(?i)\b(?:retry(?:\s+again)?|try\s+again|wait|resets?|reset)\s+(?:in|after)\s+((?:\d+(?:\.\d+)?\s*(?:milliseconds?|msecs?|ms|seconds?|secs?|sec|s|minutes?|mins?|min|m|hours?|hrs?|hr|h)\s*)+)`)
	reAntigravityDurationPart      = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(milliseconds?|msecs?|ms|seconds?|secs?|sec|s|minutes?|mins?|min|m|hours?|hrs?|hr|h)`)
	reAntigravityRateLimitToken    = regexp.MustCompile(`(?i)\b(?:rpm|tpm)\b`)
)

func parseAntigravityTextRetryHintDuration(lowerBody string) (time.Duration, bool) {
	match := reAntigravityTextRetryDuration.FindStringSubmatch(lowerBody)
	if len(match) < 2 {
		return 0, false
	}
	parts := reAntigravityDurationPart.FindAllStringSubmatch(match[1], -1)
	if len(parts) == 0 {
		return 0, false
	}
	var total time.Duration
	for _, part := range parts {
		if len(part) < 3 {
			continue
		}
		val, errParse := strconv.ParseFloat(part[1], 64)
		if errParse != nil || val < 0 {
			continue
		}
		var unit time.Duration
		switch strings.ToLower(part[2]) {
		case "ms", "msec", "msecs", "millisecond", "milliseconds":
			unit = time.Millisecond
		case "s", "sec", "secs", "second", "seconds":
			unit = time.Second
		case "m", "min", "mins", "minute", "minutes":
			unit = time.Minute
		case "h", "hr", "hrs", "hour", "hours":
			unit = time.Hour
		default:
			continue
		}
		total += time.Duration(val * float64(unit))
	}
	return total, true
}

func hasAntigravityShortRetryHint(retryAfter *time.Duration, lowerBody string) bool {
	if retryAfter != nil && *retryAfter < antigravityCreditsShortCooldownThreshold {
		return true
	}
	if d, ok := parseAntigravityTextRetryHintDuration(lowerBody); ok && d < antigravityCreditsShortCooldownThreshold {
		return true
	}
	return false
}

func hasAntigravityRateLimitPhrase(lowerBody string) bool {
	if reAntigravityRateLimitToken.MatchString(lowerBody) {
		return true
	}
	for _, marker := range []string{
		"per-minute", "per minute", "per-second", "per second",
		"requests per", "tokens per",
		"rate limit", "rate_limit", "rate-limit", "throttl",
	} {
		if strings.Contains(lowerBody, marker) {
			return true
		}
	}
	return false
}

func extractAntigravityJSONErrorMessage(body string) string {
	var parts []string
	for _, path := range []string{"error.message", "message", "response.error.message"} {
		if msg := strings.TrimSpace(ojson.Get(body, path).String()); msg != "" {
			parts = append(parts, msg)
		}
	}
	return strings.Join(parts, "\n")
}

func extractAntigravityJSONErrorMessageLower(body string) string {
	return strings.ToLower(extractAntigravityJSONErrorMessage(body))
}

func isAntigravityASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func isAntigravityASCIIAlpha(b byte) bool {
	return b >= 'a' && b <= 'z'
}

func containsAntigravityStandaloneDailyWord(lower string) bool {
	const needle = "daily"
	offset := 0
	for {
		idx := strings.Index(lower[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)
		validBefore := true
		if start > 0 {
			prev := lower[start-1]
			if isAntigravityASCIIAlphaNum(prev) || prev == '_' || prev == '-' || prev == '.' || prev == '/' {
				validBefore = false
			}
		}
		validAfter := true
		if end < len(lower) {
			next := lower[end]
			if isAntigravityASCIIAlphaNum(next) || next == '_' || next == '-' {
				validAfter = false
			} else if next == '.' && end+1 < len(lower) && isAntigravityASCIIAlpha(lower[end+1]) {
				validAfter = false
			}
		}
		if validBefore && validAfter {
			return true
		}
		offset = end
	}
}

var (
	reAntigravityDailyGoogleHost = regexp.MustCompile(`(?i)[a-z0-9.-]*daily[a-z0-9.-]*\.googleapis\.com|\bdaily-cloudcode-pa\b`)
	reAntigravityDailyCamelCase  = regexp.MustCompile(`(?:^|[^A-Za-z0-9])Daily[A-Z]|[A-Za-z0-9]Daily(?:[A-Z]|$|[^a-z0-9])`)
	reAntigravityDailySnakeCase  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])daily_|_daily(?:$|[^a-z0-9])`)
)

func stripAntigravityDailyGoogleHosts(text string) string {
	if text == "" || !strings.Contains(strings.ToLower(text), "daily") {
		return text
	}
	return reAntigravityDailyGoogleHost.ReplaceAllString(text, " ")
}

var antigravityHardQuotaMessageTextMarkers = []string{
	"per day",
	"billing account",
	"individual quota reached",
	"generate_content_tokens_per_model_per_user",
	"https://one.google.com/ai",
	"https://aistudio.google.com/docs/billing#project-spend-caps",
	"https://aistudio.google.com/docs/billing#tier-spend-caps",
	"https://aistudio.google.com/docs/billing#prepay",
	"https://ai.google.dev/gemini-api/docs/billing#project-spend-caps",
	"https://ai.google.dev/gemini-api/docs/billing#tier-spend-caps",
	"https://ai.google.dev/gemini-api/docs/billing#prepay",
	"https://ai.studio/spend",
	"https://ai.studio/billing",
	"https://ai.studio/projects",
}

// containsAntigravityDailyQuotaToken matches "daily" as a standalone word,
// CamelCase segment, acronym/digit + TitleCase segment, or delimited token
// ("daily", "DailyRequestsPerUser", "APIDailyRequestsPerUser",
// "V1DailyRequestsPerUser", "perDailyLimit", "daily_limit", "daily-limit",
// "FreeTier-Daily", "DAILY_QUOTA_EXCEEDED") while rejecting substrings embedded
// inside unrelated words (such as "projects/dailymotion", "DAILYMOTION",
// "projects/daily123", or "projects/123daily") and dot-joined hostnames.
func containsAntigravityDailyQuotaToken(text string) bool {
	const n = len("daily")
	for i := 0; i+n <= len(text); i++ {
		if !strings.EqualFold(text[i:i+n], "daily") {
			continue
		}
		tok := text[i : i+n]
		validBefore := true
		if i > 0 {
			prev := text[i-1]
			isPrevLower := prev >= 'a' && prev <= 'z'
			isPrevUpper := prev >= 'A' && prev <= 'Z'
			isPrevDigit := prev >= '0' && prev <= '9'
			if isPrevLower || isPrevUpper || isPrevDigit {
				isStartUpper := tok[0] >= 'A' && tok[0] <= 'Z'
				isSecondLower := tok[1] >= 'a' && tok[1] <= 'z'
				validBefore = (isPrevLower && isStartUpper) || ((isPrevUpper || isPrevDigit) && isStartUpper && isSecondLower)
			} else if prev == '.' {
				validBefore = false
			}
		}
		validAfter := true
		end := i + n
		if end < len(text) {
			next := text[end]
			isNextLower := next >= 'a' && next <= 'z'
			isNextUpper := next >= 'A' && next <= 'Z'
			isNextDigit := next >= '0' && next <= '9'
			if isNextLower || isNextUpper || isNextDigit {
				validAfter = tok[n-1] >= 'a' && tok[n-1] <= 'z' && isNextUpper
			} else if next == '.' && end+1 < len(text) {
				afterDot := text[end+1]
				if (afterDot >= 'a' && afterDot <= 'z') || (afterDot >= 'A' && afterDot <= 'Z') {
					validAfter = false
				}
			}
		}
		if validBefore && validAfter {
			return true
		}
	}
	return false
}

func hasAntigravityStructuredQuotaText(text string) bool {
	if text == "" {
		return false
	}
	cleaned := stripAntigravityDailyGoogleHosts(text)
	if containsAntigravityDailyQuotaToken(cleaned) {
		return true
	}
	lower := strings.ToLower(cleaned)
	for _, marker := range antigravityHardQuotaMessageTextMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func hasAntigravityHardQuotaMessageText(text string) bool {
	if text == "" {
		return false
	}
	cleaned := stripAntigravityDailyGoogleHosts(text)
	lower := strings.ToLower(cleaned)
	if containsAntigravityStandaloneDailyWord(lower) ||
		reAntigravityDailyCamelCase.MatchString(cleaned) ||
		reAntigravityDailySnakeCase.MatchString(cleaned) {
		return true
	}
	for _, marker := range antigravityHardQuotaMessageTextMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func hasExplicitAntigravityQuotaPhrase(lowerText string) bool {
	if hasAntigravityHardQuotaMessageText(lowerText) {
		return true
	}
	if strings.Contains(lowerText, "resource has been exhausted") && strings.Contains(lowerText, "quota") {
		return true
	}
	for _, marker := range []string{
		"quota exhausted", "quota_exhausted",
		"quota_endpoint_exhausted", "quota_product_exhausted",
		"quota_recipe_exhausted", "gemini_enterprise_user_quota_exhausted",
		"monetization_denied", "user_spend_cap_exceeded",
		"prepaid_balance_exhausted", "project_spend_cap_exceeded", "project_spend_cap_exhausted",
		"billing_account_spend_limit_exceeded", "billing_account_spend_limit_exhausted",
		"quota exceeded", "quota_exceeded",
		"exhausted your quota", "exceeded your quota", "quota has been exhausted", "out of quota",
		"quota limit", "insufficient quota", "insufficient_quota",
		"insufficient_g1_credits_balance",
		"usage limit reached", "usage_limit_reached",
		"credit balance too low", "credit_balance_too_low",
	} {
		if strings.Contains(lowerText, marker) {
			return true
		}
	}
	return false
}

func isAntigravityRateLimitCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "rate_limit_exceeded", "rate_limited", "rate_limit", "too_many_requests", "throttled":
		return true
	default:
		return false
	}
}

func hasPositiveQuotaErrorMetadata(err error) bool {
	if isCredentialScopedError(err) {
		return true
	}
	type modelCooldownMarker interface {
		IsModelCooldown() bool
	}
	var mc modelCooldownMarker
	if errors.As(err, &mc) && mc != nil && mc.IsModelCooldown() {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(errorCodeFromError(err))) {
	case "quota_exhausted", "quota", "resource_exhausted", "insufficient_quota", "credit_balance_too_low", "quota_exceeded", "usage_limit_reached", "credential_quota", "model_cooldown":
		return true
	}
	return false
}

func isAntigravityCreditsQuota429(err error, retryAfter *time.Duration) bool {
	if isTransientRateLimitError(err) || isCloudflareChallengeError(err) {
		return false
	}
	if statusCodeFromError(err) == http.StatusPaymentRequired {
		return true
	}
	body := unwrapGoogleRPCErrorObjectString(strings.TrimSpace(extractErrorBody(err)))
	lowerBody := strings.ToLower(body)
	if looksLikeHTMLErrorBody(lowerBody) {
		return false
	}
	if ojson.Valid(body) {
		var sawQuotaReason, sawTypedRateLimitReason, sawUntypedRateLimitReason, sawModelCapacityReason bool
		for _, detailsPath := range []string{"error.details", "details", "response.error.details"} {
			ojson.Get(body, detailsPath).ForEach(func(_, detail ojson.Result) bool {
				detailType := strings.TrimSpace(detail.Get("@type").String())
				reason := strings.ToUpper(strings.TrimSpace(detail.Get("reason").String()))
				if detailType == "type.googleapis.com/google.rpc.ErrorInfo" {
					switch reason {
					case "QUOTA_EXHAUSTED",
						"QUOTA_ENDPOINT_EXHAUSTED",
						"QUOTA_PRODUCT_EXHAUSTED",
						"QUOTA_RECIPE_EXHAUSTED",
						"MONETIZATION_DENIED",
						"USER_SPEND_CAP_EXCEEDED",
						"PREPAID_BALANCE_EXHAUSTED",
						"PROJECT_SPEND_CAP_EXCEEDED",
						"PROJECT_SPEND_CAP_EXHAUSTED",
						"INSUFFICIENT_G1_CREDITS_BALANCE",
						"BILLING_ACCOUNT_SPEND_LIMIT_EXCEEDED",
						"BILLING_ACCOUNT_SPEND_LIMIT_EXHAUSTED",
						"GEMINI_ENTERPRISE_USER_QUOTA_EXHAUSTED":
						sawQuotaReason = true
					case "MODEL_CAPACITY_EXHAUSTED":
						sawModelCapacityReason = true
					case "RATE_LIMIT_EXCEEDED":
						sawTypedRateLimitReason = true
					}
					for _, field := range []string{"reason", "metadata.quota_metric", "metadata.quota_limit"} {
						if v := detail.Get(field); v.Type == ojson.String && hasAntigravityStructuredQuotaText(v.String()) {
							sawQuotaReason = true
							break
						}
					}
					if !sawQuotaReason {
						if v := detail.Get("metadata.description"); v.Type == ojson.String && hasAntigravityHardQuotaMessageText(v.String()) {
							sawQuotaReason = true
						}
					}
					return true
				}
				if detailType == "type.googleapis.com/google.rpc.QuotaFailure" {
					detail.Get("violations").ForEach(func(_, v ojson.Result) bool {
						for _, field := range []string{"quotaId", "quota_id", "quotaMetric", "quota_metric", "subject"} {
							if s := v.Get(field); s.Type == ojson.String && hasAntigravityStructuredQuotaText(s.String()) {
								sawQuotaReason = true
								return false
							}
						}
						if s := v.Get("description"); s.Type == ojson.String && hasAntigravityHardQuotaMessageText(s.String()) {
							sawQuotaReason = true
							return false
						}
						return true
					})
					return true
				}
				if detailType == "type.googleapis.com/google.rpc.Help" {
					detail.Get("links").ForEach(func(_, link ojson.Result) bool {
						for _, field := range []string{"url", "description"} {
							if s := link.Get(field); s.Type == ojson.String && hasAntigravityHardQuotaMessageText(s.String()) {
								sawQuotaReason = true
								return false
							}
						}
						return true
					})
					return true
				}
				if detailType == "type.googleapis.com/google.rpc.LocalizedMessage" {
					if s := detail.Get("message"); s.Type == ojson.String && hasAntigravityHardQuotaMessageText(s.String()) {
						sawQuotaReason = true
					}
					return true
				}
				// Untyped generic JSON RATE_LIMIT_EXCEEDED details may only
				// reject or defer and cannot positively authorize credits
				// fallback on their own; strictly require google.rpc.ErrorInfo
				// for positive quota, capacity, and rate-limit reason signals.
				if detailType == "" && reason == "RATE_LIMIT_EXCEEDED" {
					sawUntypedRateLimitReason = true
				}
				return true
			})
		}
		if sawModelCapacityReason {
			return false
		}
		if sawQuotaReason {
			return true
		}
		msg := extractAntigravityJSONErrorMessage(body)
		msgLower := strings.ToLower(msg)
		if hasAntigravityHardQuotaMessageText(msg) {
			return true
		}
		if sawTypedRateLimitReason {
			return retryAfter != nil && *retryAfter >= antigravityCreditsShortCooldownThreshold
		}
		if sawUntypedRateLimitReason && (retryAfter == nil || *retryAfter < antigravityCreditsShortCooldownThreshold) {
			return false
		}
		if isAntigravityRateLimitCode(errorCodeFromError(err)) {
			return retryAfter != nil && *retryAfter >= antigravityCreditsShortCooldownThreshold
		}
		codePaths := []string{"error.code", "error.type", "code", "type", "response.error.code", "response.error.type"}
		for _, path := range codePaths {
			if isAntigravityRateLimitCode(ojson.Get(body, path).String()) {
				return retryAfter != nil && *retryAfter >= antigravityCreditsShortCooldownThreshold
			}
		}
		if hasAntigravityShortRetryHint(retryAfter, msgLower) || hasAntigravityRateLimitPhrase(msgLower) {
			return false
		}
		for _, path := range codePaths {
			switch strings.ToLower(strings.TrimSpace(ojson.Get(body, path).String())) {
			case "quota_exhausted", "quota_endpoint_exhausted", "quota_product_exhausted", "quota_recipe_exhausted",
				"monetization_denied", "user_spend_cap_exceeded", "prepaid_balance_exhausted",
				"project_spend_cap_exceeded", "project_spend_cap_exhausted",
				"insufficient_g1_credits_balance",
				"billing_account_spend_limit_exceeded", "billing_account_spend_limit_exhausted",
				"gemini_enterprise_user_quota_exhausted",
				"quota_exceeded", "usage_limit_reached", "insufficient_quota", "resource_exhausted", "credit_balance_too_low":
				return true
			}
		}
		if hasPositiveQuotaErrorMetadata(err) {
			return true
		}
		if strings.EqualFold(strings.TrimSpace(ojson.Get(body, "error.status").String()), "RESOURCE_EXHAUSTED") {
			if retryAfter != nil {
				return *retryAfter >= antigravityCreditsShortCooldownThreshold
			}
			return hasExplicitAntigravityQuotaPhrase(msgLower)
		}
		return hasExplicitAntigravityQuotaPhrase(msgLower)
	}
	// Evaluate hard-quota / billing exhaustion markers before short-term rate-limit
	// phrases (e.g. "100 requests per day" contains both "requests per" and "per day")
	// to match executor hard-quota classification 1:1.
	if hasAntigravityHardQuotaMessageText(body) {
		return true
	}
	if hasAntigravityShortRetryHint(retryAfter, lowerBody) || hasAntigravityRateLimitPhrase(lowerBody) {
		return false
	}
	if isAntigravityRateLimitCode(errorCodeFromError(err)) {
		return retryAfter != nil && *retryAfter >= antigravityCreditsShortCooldownThreshold
	}
	if hasPositiveQuotaErrorMetadata(err) {
		return true
	}
	return hasExplicitAntigravityQuotaPhrase(lowerBody)
}

func isAntigravityCreditsCapacity503(err error) bool {
	if isAntigravityTOSPoolPauseError(err) {
		return false
	}
	body := unwrapGoogleRPCErrorObjectString(strings.TrimSpace(extractErrorBody(err)))
	lowerBody := strings.ToLower(body)
	if looksLikeHTMLErrorBody(lowerBody) || strings.Contains(lowerBody, "tos_violation") {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(errorCodeFromError(err))) {
	case "home_kv_unavailable", "home_unavailable", "home_fallback_unsupported", "thread_auth_unavailable", "manager_unavailable", "session_auth_retry", ErrorCodeAntigravityTOSPoolPaused:
		return false
	case "model_capacity_exhausted", "capacity_exhausted", "quota_exhausted", "resource_exhausted":
		return true
	}
	if ojson.Valid(body) {
		var matchedReason bool
		ojson.Get(body, "error.details").ForEach(func(_, detail ojson.Result) bool {
			switch strings.ToUpper(strings.TrimSpace(detail.Get("reason").String())) {
			case "MODEL_CAPACITY_EXHAUSTED", "CAPACITY_EXHAUSTED", "QUOTA_EXHAUSTED", "RESOURCE_EXHAUSTED":
				matchedReason = true
				return false
			}
			return true
		})
		if matchedReason {
			return true
		}
		for _, path := range []string{"error.status", "error.code", "error.type", "code", "type"} {
			switch strings.ToUpper(strings.TrimSpace(ojson.Get(body, path).String())) {
			case "MODEL_CAPACITY_EXHAUSTED", "CAPACITY_EXHAUSTED", "QUOTA_EXHAUSTED", "RESOURCE_EXHAUSTED":
				return true
			}
		}
	}
	return strings.Contains(lowerBody, "model_capacity_exhausted") ||
		strings.Contains(lowerBody, "no capacity available") ||
		strings.Contains(lowerBody, "capacity exhausted") ||
		strings.Contains(lowerBody, "capacity_exhausted") ||
		strings.Contains(lowerBody, "quota exhausted") ||
		strings.Contains(lowerBody, "quota_exhausted") ||
		strings.Contains(lowerBody, "resource_exhausted")
}

func onlyAntigravityProviders(providers []string) bool {
	seen := false
	for _, p := range providers {
		trimmed := strings.TrimSpace(p)
		if trimmed == "" {
			continue
		}
		if !isAntigravityProvider(trimmed) {
			return false
		}
		seen = true
	}
	return seen
}

func antigravityCreditsFallbackProvider(provider string, err error, providers []string) string {
	if p := strings.TrimSpace(provider); p != "" {
		return p
	}
	if p := attemptProviderFromError(err); p != "" {
		return p
	}
	if onlyAntigravityProviders(providers) {
		return "antigravity"
	}
	return ""
}

func isAntigravityCreditsEligibleAttemptError(err error) bool {
	if err == nil ||
		isRequestTerminatedError(err) ||
		isCredentialTerminatedError(err) ||
		isRequestStopError(err) ||
		isRequestInvalidError(err) ||
		IsTerminalAuthError(err) ||
		isTransientRateLimitError(err) ||
		isAntigravityTerminalPolicyStopError("antigravity", err) {
		return false
	}
	switch statusCodeFromError(err) {
	case http.StatusTooManyRequests:
		retryAfter := retryAfterFromError(err)
		var cooldownErr *modelCooldownError
		if errors.As(err, &cooldownErr) && cooldownErr != nil {
			retryAfter = retryAfterFromError(cooldownErr.Unwrap())
		}
		return isAntigravityCreditsQuota429(err, retryAfter)
	case http.StatusServiceUnavailable:
		return isAntigravityCreditsCapacity503(err)
	default:
		return false
	}
}

func shouldAttemptAntigravityCreditsFallback(m *Manager, lastErr error, providers []string) bool {
	return shouldAttemptAntigravityCreditsFallbackForProvider(m, "", lastErr, providers)
}

func shouldAttemptAntigravityCreditsFallbackForProvider(m *Manager, provider string, lastErr error, providers []string) bool {
	effectiveProvider := antigravityCreditsFallbackProvider(provider, lastErr, providers)
	if isRequestTerminatedError(lastErr) ||
		isCredentialTerminatedError(lastErr) ||
		isRequestStopError(lastErr) ||
		isTerminalRequestStopErrorForProvider(effectiveProvider, lastErr) ||
		isSchedulerRejectError(lastErr) ||
		hasRoundEndedBySchedulerReject(lastErr) ||
		isRequestInvalidError(lastErr) ||
		IsTerminalAuthError(lastErr) ||
		isTransientRateLimitError(lastErr) ||
		isAntigravityTerminalPolicyStopError(effectiveProvider, lastErr) {
		return false
	}
	status := statusCodeFromError(lastErr)
	log.WithFields(log.Fields{
		"lastErr":   errorString(lastErr),
		"status":    status,
		"providers": providers,
	}).Debug("shouldAttemptAntigravityCreditsFallback")
	if m == nil || lastErr == nil || m.HomeEnabled() {
		return false
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil || !cfg.QuotaExceeded.AntigravityCredits {
		return false
	}
	switch status {
	case http.StatusTooManyRequests:
		retryAfter := retryAfterFromError(lastErr)
		var cooldownErr *modelCooldownError
		if errors.As(lastErr, &cooldownErr) && cooldownErr != nil {
			// A modelCooldownError wrapped in trustedRetryAfterError exposes the live
			// remaining cooldown rather than the original upstream retry hint; defer to
			// any hint carried by the underlying cause so credits admission uses the
			// stored upstream hint instead of mistaking final countdown minutes for a
			// short transient rate limit.
			retryAfter = retryAfterFromError(cooldownErr.Unwrap())
		}
		return isAntigravityCreditsQuota429(lastErr, retryAfter)
	case http.StatusPaymentRequired:
		// A credential already refused for this request remains ineligible for credits.
		return isAntigravityCreditsQuota429(lastErr, nil)
	case http.StatusServiceUnavailable:
		return isAntigravityCreditsCapacity503(lastErr)
	case 0:
		var authErr *Error
		if errors.As(lastErr, &authErr) && authErr != nil {
			return authErr.Code == "auth_not_found" || authErr.Code == "auth_unavailable" || authErr.Code == "model_cooldown"
		}
		return false
	default:
		return false
	}
}

func (m *Manager) antigravityCreditsStateModel(auth *Auth, routeModel string) string {
	stateModel := m.selectionModelKeyForAuth(auth, routeModel)
	if stateModel == "" {
		stateModel = canonicalModelKey(routeModel)
	}
	return stateModel
}

func (m *Manager) handleAntigravityCreditsPrepareError(creditsCtx context.Context, c creditsCandidateEntry, routeModel string, creditsOpts cliproxyexecutor.Options, errPrepare error, prepareSeq uint64) error {
	if errCtx := creditsCtx.Err(); errCtx != nil {
		return errCtx
	}
	if errCancel := claudeOAuthRequestCancellation(creditsCtx, c.auth, errPrepare); errCancel != nil {
		return errCancel
	}
	result := Result{
		AuthID:            c.auth.ID,
		AccountID:         c.auth.ConfiguredAccountID(),
		accountIDCaptured: true,
		Provider:          c.provider,
		Model:             m.antigravityCreditsStateModel(c.auth, routeModel),
		RouteModel:        routeModel,
		Success:           false,
		Error:             resultErrorFromError(errPrepare),
		Options:           creditsOpts,
		AccessToken:       authAccessTokenForRequest(creditsCtx, c.auth, creditsOpts.Headers),
		RefreshToken:      authRefreshToken(c.auth),
		CredentialVersion: c.auth.CredentialVersion,
		RegistrationEpoch: c.auth.RegistrationEpoch,
		ExecutionSeq:      prepareSeq,
	}
	if ra := retryAfterFromError(errPrepare); ra != nil {
		result.RetryAfter = ra
	}
	if isCredentialScopedError(errPrepare) {
		result.CredentialScope = true
	}
	action, okAction := matchRequestScopedErrorAction(c.auth, errPrepare, m.requestScopedErrorConfig(creditsCtx))
	applyRequestScopedActionToResult(errPrepare, action, okAction, &result)
	if shouldWrapRequestScopedContinueError(c.provider, errPrepare, action, okAction) {
		errPrepare = wrapRequestScopedContinueError(errPrepare)
	}
	m.MarkResult(creditsCtx, result)
	if isRequestTerminatedError(errPrepare) || isRequestStopError(errPrepare) || isTerminalRequestStopErrorForProvider(c.provider, errPrepare) || isTOSViolationErrorForProvider(c.provider, errPrepare) || isTOSViolationResultError(result.Error) {
		if !isRequestStopError(errPrepare) && isAntigravityTerminalPolicyStopError(c.provider, errPrepare) {
			return wrapRequestStopError(errPrepare)
		}
		return errPrepare
	}
	if isRequestScopedStop(action, okAction) {
		return wrapRequestStopError(errPrepare)
	}
	if !okAction && (isRequestInvalidError(errPrepare) || isAntigravityValidationRequiredError(errPrepare)) {
		return errPrepare
	}
	return nil
}

func (m *Manager) tryAntigravityCreditsExecute(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, bool, error) {
	updateInFlightScopeProvider(ctx, "antigravity")
	if m != nil && m.HomeEnabled() {
		return cliproxyexecutor.Response{}, false, &Error{Code: "home_fallback_unsupported", Message: "Home does not support Antigravity credits fallback", HTTPStatus: http.StatusServiceUnavailable}
	}
	if !m.localExecutionAllowed() {
		return cliproxyexecutor.Response{}, false, nil
	}
	routeModel := req.Model
	candidateOpts := opts
	if len(candidateOpts.OriginalRequest) == 0 && len(req.Payload) > 0 {
		candidateOpts.OriginalRequest = req.Payload
	}
	candidates, errCandidates := m.findAllAntigravityCreditsCandidateAuths(ctx, routeModel, candidateOpts)
	if errCandidates != nil {
		return cliproxyexecutor.Response{}, false, errCandidates
	}
	return m.tryAntigravityCreditsExecuteCandidates(ctx, req, opts, routeModel, candidates)
}

func (m *Manager) isSessionAffinityBoundToOtherAuth(routeModel string, opts cliproxyexecutor.Options, authID string) bool {
	if m == nil || strings.TrimSpace(authID) == "" {
		return false
	}
	affinity, ok := m.Selector().(*SessionAffinitySelector)
	if !ok || affinity == nil {
		return false
	}
	selectionModel := authSelectionModelFromOptions(opts, routeModel)
	boundAuthID, okBound := affinity.peekBoundAuthForRequest([]string{"antigravity"}, selectionModel, opts)
	return okBound && boundAuthID != "" && boundAuthID != authID
}

func (m *Manager) tryAntigravityCreditsExecuteCandidates(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, routeModel string, candidates []creditsCandidateEntry) (cliproxyexecutor.Response, bool, error) {
	maxRetryCredentials := m.MaxRetryCredentials()
	refusedAuths := requestRefusedAuthsFromContext(ctx)
	priorAttempted := requestAttemptedAuthsFromContext(ctx)
	candidateOpts := opts
	if len(candidateOpts.OriginalRequest) == 0 && len(req.Payload) > 0 {
		candidateOpts.OriginalRequest = req.Payload
	}
	attempted := make(map[string]struct{})
	for _, c := range candidates {
		if errCtx := ctx.Err(); errCtx != nil {
			return cliproxyexecutor.Response{}, false, errCtx
		}
		if _, refused := refusedAuths[c.auth.ID]; refused {
			continue
		}
		if maxRetryCredentials > 0 && len(attempted) >= maxRetryCredentials {
			break
		}
		models, pooled, aliasResult, routing := m.executionModelCandidatesWithAlias(c.auth, routeModel)
		if len(models) == 0 {
			continue
		}
		creditsOpts := ensureRequestedModelMetadata(opts, routeModel)
		clearSchedulerSelectionID(creditsOpts.Metadata)
		if isCrossAccountFailoverAttempt(creditsOpts.Metadata, attempted, refusedAuths, priorAttempted, c.auth.ID) ||
			m.isSessionAffinityBoundToOtherAuth(routeModel, candidateOpts, c.auth.ID) {
			creditsOpts.Metadata = setCrossAccountFailoverMetadata(creditsOpts.Metadata)
		}
		attempted[c.auth.ID] = struct{}{}
		recordRequestAttemptedAuth(ctx, c.auth.ID)
		creditsCtx := WithAntigravityCredits(ctx)
		creditsCtx = m.WithAuthTransport(creditsCtx, c.auth)
		creditsCtx = m.withAntigravityModelState(creditsCtx, c.auth)
		creditsCtx = contextWithRequestedModelAlias(creditsCtx, creditsOpts, routeModel)
		creditsCtx = coreusage.WithSelectionID(creditsCtx, "")
		creditsCtx = m.newUpstreamAttemptContext(creditsCtx)
		prepareSeq := m.nextExecutionSeq()
		preparedAuth, errPrepare := m.prepareRequestAuth(creditsCtx, c.executor, c.auth)
		if errPrepare != nil {
			if preparedAuth != nil {
				c.auth = preparedAuth
			}
			if errAbort := m.handleAntigravityCreditsPrepareError(creditsCtx, c, routeModel, creditsOpts, errPrepare, prepareSeq); errAbort != nil {
				return cliproxyexecutor.Response{}, false, errAbort
			}
			continue
		}
		c.auth = preparedAuth
		publishSelectedAuthMetadata(creditsOpts.Metadata, c.auth)
		didRefreshOnUnauthorized := false
		for _, upstreamModel := range models {
			creditsCtx = m.newUpstreamAttemptContext(creditsCtx)
			resultModel := m.stateModelForExecution(c.auth, routeModel, upstreamModel, pooled)
			execReq := req
			execReq.Model = upstreamModel
			execOpts := creditsOpts
			payload := execOpts.OriginalRequest
			if len(payload) == 0 {
				payload = execReq.Payload
			}
			execOpts.Metadata = ensureCanonicalSessionMetadata(execOpts.Metadata, execOpts.Headers, payload)
			var errIntercept error
			execReq, execOpts, errIntercept = prepareRequestAfterAuth(creditsCtx, c.executor, c.auth, c.provider, execReq, execOpts, requestedModelAliasFromOptions(execOpts, routeModel))
			if errIntercept != nil {
				if isCredentialTerminatedError(errIntercept) {
					recordRequestRefusedAuth(ctx, c.auth.ID)
					break
				}
				return cliproxyexecutor.Response{}, false, errIntercept
			}
			var activeAuth atomic.Pointer[Auth]
			activeAuth.Store(c.auth)
			refreshExecCtx := func(base context.Context) context.Context {
				return m.withExecutionAuthRefresh(syncMetadataSessionToContext(base, execOpts.Metadata), executionAuthRefreshOptions{
					onAuthUpdated: func(updated *Auth) {
						if updated != nil {
							activeAuth.Store(updated.Clone())
						}
					},
				})
			}
			syncActiveAuth := func() {
				if currentAuth := activeAuth.Load(); currentAuth != nil && currentAuth != c.auth {
					c.auth = currentAuth
				}
			}
			creditsCtx = refreshExecCtx(creditsCtx)
			executionSeq := m.nextExecutionSeq()
			attemptStart := time.Now()
			resp, errExec := c.executor.Execute(creditsCtx, c.auth, execReq, execOpts)
			syncActiveAuth()
			errExec = markUpstreamExecutionAttemptFromContext(creditsCtx, errExec)
			if errExec != nil {
				if errCtx := creditsCtx.Err(); errCtx != nil {
					return cliproxyexecutor.Response{}, false, errCtx
				}
				refreshed, okRefresh, errRefresh := m.refreshAfterUnauthorizedForRequest(newUpstreamAttemptContext(creditsCtx), c.auth, errExec, didRefreshOnUnauthorized, execOpts.Headers)
				if errRefresh != nil {
					return cliproxyexecutor.Response{}, false, errRefresh
				}
				if errCtx := creditsCtx.Err(); errCtx != nil {
					return cliproxyexecutor.Response{}, false, errCtx
				}
				if okRefresh {
					c.auth = refreshed
					activeAuth.Store(c.auth)
					publishSelectedAuthMetadata(execOpts.Metadata, c.auth)
					didRefreshOnUnauthorized = true
					creditsCtx = refreshExecCtx(m.newUpstreamAttemptContext(creditsCtx))
					executionSeq = m.nextExecutionSeq()
					attemptStart = time.Now()
					resp, errExec = c.executor.Execute(creditsCtx, c.auth, execReq, execOpts)
					syncActiveAuth()
					errExec = markUpstreamExecutionAttemptFromContext(creditsCtx, errExec)
					if errCtx := creditsCtx.Err(); errCtx != nil {
						return cliproxyexecutor.Response{}, false, errCtx
					}
				}
			}
			if errCancel := claudeOAuthRequestCancellation(creditsCtx, c.auth, errExec); errCancel != nil {
				return cliproxyexecutor.Response{}, false, errCancel
			}
			result := Result{AuthID: c.auth.ID, AccountID: c.auth.ConfiguredAccountID(), accountIDCaptured: true, Provider: c.provider, Model: resultModel, RouteModel: routeModel, Success: errExec == nil, CompletedResponse: errExec == nil && !resp.Incomplete && isCompletedExecutionPayload(resp.Payload), Options: execOpts, startedAt: attemptStart, AccessToken: authAccessTokenForRequest(creditsCtx, c.auth, execOpts.Headers), RefreshToken: authRefreshToken(c.auth), CredentialVersion: c.auth.CredentialVersion, RegistrationEpoch: c.auth.RegistrationEpoch, ExecutionSeq: executionSeq}
			if errExec != nil {
				result.Error = resultErrorFromError(errExec)
				if ra := retryAfterFromError(errExec); ra != nil {
					result.RetryAfter = ra
				}
				if isCredentialScopedError(errExec) {
					result.CredentialScope = true
				}
				if statusCodeFromError(errExec) == http.StatusPaymentRequired {
					recordRequestRefusedAuth(ctx, c.auth.ID)
					result.CredentialScope = true
				}
				action, okAction := matchRequestScopedErrorAction(c.auth, errExec, m.requestScopedErrorConfig(creditsCtx))
				applyRequestScopedActionToResult(errExec, action, okAction, &result)
				if shouldWrapRequestScopedContinueError(c.provider, errExec, action, okAction) {
					errExec = wrapRequestScopedContinueError(errExec)
				}
				m.MarkResult(creditsCtx, result)
				if isRequestTerminatedError(errExec) || isRequestStopError(errExec) || isTerminalRequestStopErrorForProvider(c.provider, errExec) || isTOSViolationErrorForProvider(c.provider, errExec) || isTOSViolationResultError(result.Error) {
					if !isRequestStopError(errExec) && isAntigravityTerminalPolicyStopError(c.provider, errExec) {
						return cliproxyexecutor.Response{}, false, wrapRequestStopError(errExec)
					}
					return cliproxyexecutor.Response{}, false, errExec
				}
				if isRequestScopedStop(action, okAction) {
					return cliproxyexecutor.Response{}, false, wrapRequestStopError(errExec)
				}
				if !okAction && (isRequestInvalidError(errExec) || isAntigravityValidationRequiredError(errExec)) {
					return cliproxyexecutor.Response{}, false, errExec
				}
				if result.CredentialScope {
					break
				}
				continue
			}
			m.MarkResult(creditsCtx, result)
			attemptAliasResult := resolveAttemptAliasResult(routing, c.auth, routeModel, upstreamModel, aliasResult)
			rewriteForceMappedResponse(&resp, attemptAliasResult)
			return resp, true, nil
		}
	}
	return cliproxyexecutor.Response{}, false, nil
}

func (m *Manager) tryAntigravityCreditsExecuteStream(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, bool, error) {
	updateInFlightScopeProvider(ctx, "antigravity")
	if m != nil && m.HomeEnabled() {
		return nil, false, &Error{Code: "home_fallback_unsupported", Message: "Home does not support Antigravity credits fallback", HTTPStatus: http.StatusServiceUnavailable}
	}
	if !m.localExecutionAllowed() {
		return nil, false, nil
	}
	routeModel := req.Model
	candidateOpts := opts
	if len(candidateOpts.OriginalRequest) == 0 && len(req.Payload) > 0 {
		candidateOpts.OriginalRequest = req.Payload
	}
	candidates, errCandidates := m.findAllAntigravityCreditsCandidateAuths(ctx, routeModel, candidateOpts)
	if errCandidates != nil {
		return nil, false, errCandidates
	}
	return m.tryAntigravityCreditsExecuteStreamCandidates(ctx, req, opts, routeModel, candidates)
}

func (m *Manager) tryAntigravityCreditsExecuteStreamCandidates(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, routeModel string, candidates []creditsCandidateEntry) (*cliproxyexecutor.StreamResult, bool, error) {
	maxRetryCredentials := m.MaxRetryCredentials()
	refusedAuths := requestRefusedAuthsFromContext(ctx)
	priorAttempted := requestAttemptedAuthsFromContext(ctx)
	candidateOpts := opts
	if len(candidateOpts.OriginalRequest) == 0 && len(req.Payload) > 0 {
		candidateOpts.OriginalRequest = req.Payload
	}
	attempted := make(map[string]struct{})
	for _, c := range candidates {
		if errCtx := ctx.Err(); errCtx != nil {
			return nil, false, errCtx
		}
		if _, refused := refusedAuths[c.auth.ID]; refused {
			continue
		}
		if maxRetryCredentials > 0 && len(attempted) >= maxRetryCredentials {
			break
		}
		models, pooled, aliasResult, routing := m.executionModelCandidatesWithAlias(c.auth, routeModel)
		if len(models) == 0 {
			continue
		}
		creditsOpts := ensureRequestedModelMetadata(opts, routeModel)
		clearSchedulerSelectionID(creditsOpts.Metadata)
		if isCrossAccountFailoverAttempt(creditsOpts.Metadata, attempted, refusedAuths, priorAttempted, c.auth.ID) ||
			m.isSessionAffinityBoundToOtherAuth(routeModel, candidateOpts, c.auth.ID) {
			creditsOpts.Metadata = setCrossAccountFailoverMetadata(creditsOpts.Metadata)
		}
		attempted[c.auth.ID] = struct{}{}
		recordRequestAttemptedAuth(ctx, c.auth.ID)
		creditsCtx := WithAntigravityCredits(ctx)
		creditsCtx = m.WithAuthTransport(creditsCtx, c.auth)
		creditsCtx = m.withAntigravityModelState(creditsCtx, c.auth)
		creditsCtx = contextWithRequestedModelAlias(creditsCtx, creditsOpts, routeModel)
		creditsCtx = coreusage.WithSelectionID(creditsCtx, "")
		creditsCtx = m.newUpstreamAttemptContext(creditsCtx)
		prepareSeq := m.nextExecutionSeq()
		preparedAuth, errPrepare := m.prepareRequestAuth(creditsCtx, c.executor, c.auth)
		if errPrepare != nil {
			if preparedAuth != nil {
				c.auth = preparedAuth
			}
			if errAbort := m.handleAntigravityCreditsPrepareError(creditsCtx, c, routeModel, creditsOpts, errPrepare, prepareSeq); errAbort != nil {
				return nil, false, errAbort
			}
			continue
		}
		c.auth = preparedAuth
		publishSelectedAuthMetadata(creditsOpts.Metadata, c.auth)
		creditsCtx = syncMetadataSessionToContext(creditsCtx, creditsOpts.Metadata)
		result, errStream := m.executeStreamWithModelPool(creditsCtx, c.executor, c.auth, c.provider, req, creditsOpts, routeModel, "", models, pooled, aliasResult, routing, true, false)
		if errStream != nil {
			if statusCodeFromError(errStream) == http.StatusPaymentRequired {
				recordRequestRefusedAuth(ctx, c.auth.ID)
			}
			if isCredentialTerminatedError(errStream) {
				recordRequestRefusedAuth(ctx, c.auth.ID)
				continue
			}
			if errCtx := creditsCtx.Err(); errCtx != nil {
				return nil, false, errCtx
			}
			action, okAction := matchRequestScopedErrorAction(c.auth, errStream, m.requestScopedErrorConfig(creditsCtx))
			if shouldWrapRequestScopedContinueError(c.provider, errStream, action, okAction) {
				errStream = wrapRequestScopedContinueError(errStream)
			}
			if isRequestTerminatedError(errStream) || isRequestStopError(errStream) || isTerminalRequestStopErrorForProvider(c.provider, errStream) || isTOSViolationErrorForProvider(c.provider, errStream) {
				if !isRequestStopError(errStream) && isAntigravityTerminalPolicyStopError(c.provider, errStream) {
					return nil, false, wrapRequestStopError(errStream)
				}
				return nil, false, errStream
			}
			if isRequestScopedStop(action, okAction) {
				return nil, false, wrapRequestStopError(errStream)
			}
			if !okAction && (isRequestInvalidError(errStream) || isAntigravityValidationRequiredError(errStream) || cliproxyexecutor.IsUpstreamWebsocketTurnError(errStream)) {
				return nil, false, errStream
			}
			continue
		}
		return result, true, nil
	}
	return nil, false, nil
}

func antigravityCreditsKVUnavailableError(cause error) error {
	if cause == nil {
		return &Error{Code: "home_kv_unavailable", Message: "home kv store unavailable", HTTPStatus: http.StatusServiceUnavailable}
	}
	return &Error{Code: "home_kv_unavailable", Message: "home kv store unavailable: " + cause.Error(), HTTPStatus: http.StatusServiceUnavailable}
}

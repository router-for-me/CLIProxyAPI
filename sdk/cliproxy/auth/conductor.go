package auth

import (
	"context"
	"math"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"golang.org/x/sync/semaphore"
)

// ProviderExecutor defines the contract required by Manager to execute provider calls.
type ProviderExecutor interface {
	// Identifier returns the provider key handled by this executor.
	Identifier() string
	// Execute handles non-streaming execution and returns the provider response payload.
	Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
	// ExecuteStream handles streaming execution and returns a StreamResult containing
	// upstream headers and a channel of provider chunks.
	ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error)
	// Refresh attempts to refresh provider credentials and returns the updated auth state.
	Refresh(ctx context.Context, auth *Auth) (*Auth, error)
	// CountTokens returns the token count for the given request.
	CountTokens(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
	// HttpRequest injects provider credentials into the supplied HTTP request and executes it.
	// Callers must close the response body when non-nil.
	HttpRequest(ctx context.Context, auth *Auth, req *http.Request) (*http.Response, error)
}

// PluginAuthRefresher provides a live renewal route for plugin-owned credentials
// that cannot be renewed by their native executor.
type PluginAuthRefresher interface {
	PluginRenewalMatcher
	RefreshAuth(context.Context, *Auth) (*Auth, bool, error)
}

// APIKeyConfigExecutor provides an execution-local view without OAuth-only
// configuration. The registered executor and its shared session state stay intact.
type APIKeyConfigExecutor interface {
	ForAPIKey() ProviderExecutor
}

// RequestAuthPreparer lets an executor update missing auth metadata immediately
// before a request. Manager serializes and persists returned updates.
type RequestAuthPreparer interface {
	ShouldPrepareRequestAuth(auth *Auth) bool
	PrepareRequestAuth(ctx context.Context, auth *Auth) (*Auth, error)
}

// HomePluginRequestAuthPreparer lets a credential provider also prepare auth
// that a Home-selected plugin will consume without running the provider executor.
type HomePluginRequestAuthPreparer interface {
	RequestAuthPreparer
	ShouldPrepareHomePluginRequestAuth(auth *Auth) bool
}

// ExecutionSessionCloser allows executors to release per-session runtime resources.
type ExecutionSessionCloser interface {
	CloseExecutionSession(sessionID string)
}

// ExecutionSessionSharer reports whether a replaced executor shares its execution
// session store with the replacement executor so active sessions stay open.
type ExecutionSessionSharer interface {
	SharesExecutionSessionsWith(other ProviderExecutor) bool
}

// ExecutorUnwrapper exposes the underlying executor for wrappers so reuse and
// session-lifecycle decisions can consult the service-owned executor even when
// a wrapper hides its concrete type. Wrappers should return their immediate
// inner executor; the manager follows the chain.
type ExecutorUnwrapper interface {
	Unwrap() ProviderExecutor
}

// AuthExecutionSessionCloser allows executors to release execution sessions
// associated with a removed credential without tearing down other credentials' sessions.
type AuthExecutionSessionCloser interface {
	CloseAuthExecutionSessions(authID string)
}

// Result captures execution outcome used to adjust auth state.
type Result struct {
	// AuthID references the auth that produced this result.
	AuthID string
	// AccountID stores the configured logical account identifier captured when the attempt started.
	AccountID string
	// accountIDCaptured distinguishes an explicitly captured empty account-id from an unset Result literal.
	accountIDCaptured bool
	// Provider is copied for convenience when emitting hooks.
	Provider string
	// Model is the upstream model identifier used for the request.
	Model string
	// RouteModel is the requested logical route model before alias resolution.
	RouteModel string
	// Success marks whether the execution succeeded.
	Success bool
	// CompletedResponse reports that the upstream execution produced a completed
	// generation response (as opposed to an incomplete stream or non-generation call).
	CompletedResponse bool
	// OperatorVerify marks the result of an operator-triggered, account-pinned
	// VerifyInference probe. A completed response from such a probe is direct
	// evidence that the credential can serve again, so it may release an active
	// credential_quota cooldown that ordinary client traffic must leave in place.
	OperatorVerify bool
	// RetryAfter carries a provider supplied retry hint (e.g. 429 retryDelay).
	RetryAfter *time.Duration
	// CredentialScope indicates that the failure affects the whole credential across models (e.g. Anthropic 5h/7d unified limits).
	CredentialScope bool
	// Error describes the failure when Success is false.
	Error *Error
	// Options carries execution request options (headers, metadata, etc.) for result tracking.
	Options cliproxyexecutor.Options
	// SkipQuotaObservation reports that this result must not replace the last
	// observed watermark. Count-tokens requests reuse the credential but are not
	// generation traffic; their response headers are not a generation snapshot.
	SkipQuotaObservation bool
	// stateOnly applies credential state transitions (such as disabling an auth
	// on a late confirmed TOS_VIOLATION or revoked OAuth grant after post-terminal
	// success reconciliation) without counting a second upstream execution or
	// emitting a duplicate OnResult hook.
	stateOnly bool
	// startedAt records when the upstream attempt started so Windows Modern
	// Standby readiness only counts remote requests initiated after standby entry.
	startedAt time.Time
	// AccessToken captures the active access token under which the request was executed.
	AccessToken string
	// RefreshToken captures the refresh credential associated with the request,
	// used to distinguish a same-account OAuth token rotation from a genuine
	// credential replacement when evaluating result staleness.
	RefreshToken string
	// CredentialVersion captures the credential version under which the request was executed.
	CredentialVersion uint64
	// RegistrationEpoch captures the registration epoch under which the request was executed.
	RegistrationEpoch uint64
	// StartedAt identifies the dispatch that produced timestamped feedback.
	StartedAt time.Time
	// ObservedAt is the original feedback time if supplied by a remote executor.
	ObservedAt time.Time
	// ExecutionSeq is the manager-local monotonic sequence assigned when the
	// execution was dispatched upstream. It orders in-flight executions so a
	// success dispatched before a cooldown was recorded cannot clear that
	// cooldown. Zero means unknown (direct MarkResult callers) and is exempt
	// from the ordering guard.
	ExecutionSeq uint64
}

// Selector chooses an auth candidate for execution.
type Selector interface {
	Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error)
}

type PluginScheduler interface {
	PickAuth(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error)
}

// PluginSchedulerAcrossPriorities is an optional interface implemented by schedulers
// that opt into receiving candidates across all priority tiers.
type PluginSchedulerAcrossPriorities interface {
	SchedulerWantsAcrossPriorities() bool
}

// PluginSchedulerContinuity is an optional interface implemented by schedulers
// that evaluate bounded pre-admission and pre-output-429 continuity for Codex requests.
type PluginSchedulerContinuity interface {
	HasSchedulerContinuity() bool
	EvaluateSchedulerContinuity(context.Context, pluginapi.SchedulerContinuityRequest) (pluginapi.SchedulerContinuityResponse, bool, error)
}

// PluginSessionBindingAdvisor is an optional interface implemented by plugin hosts
// that advise native session affinity when creating or replacing a binding without
// taking over full scheduling.
type PluginSessionBindingAdvisor interface {
	HasSessionBindingAdvisor() bool
	AdviseSessionBinding(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error)
}

// PluginSessionBindingOutcomeAdvisor is an optional extension of PluginSessionBindingAdvisor
// implemented by plugin hosts that can receive a best-effort terminal outcome notification
// for the originating advisor instance that returned a validated recommendation.
type PluginSessionBindingOutcomeAdvisor interface {
	PluginSessionBindingAdvisor
	AdviseSessionBindingWithOutcome(context.Context, pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, func(result string, selectionID string), error)
}

// PluginSessionBindingRestorer is an optional interface implemented by plugin hosts
// that restore eligible explicit native session bindings after a proxy restart and
// synchronize committed bindings and explicit releases with persisted plugin hints.
type PluginSessionBindingRestorer interface {
	HasSessionBindingRestorer() bool
	LookupSessionBindingRestore(context.Context, pluginapi.SessionBindingRestoreLookupRequest) (pluginapi.SessionBindingRestoreLookupResponse, bool, func(observedAt, expiresAt time.Time, crossAccount bool, stillValid func() bool), error)
	ObserveSessionBindingCommitted(pluginapi.SessionBindingRestoreEvent, func() bool)
	ReleaseSessionBindingRestore(context.Context, pluginapi.SessionBindingRestoreReleaseEvent)
}

type pluginSchedulerState interface {
	HasScheduler() bool
}

type pluginSchedulerPriorityPool interface {
	SchedulerWantsAllPriorityCandidates() bool
}

// StoppableSelector is an optional interface for selectors that hold resources.
// Selectors that implement this interface will have Stop called during shutdown.
type StoppableSelector interface {
	Selector
	Stop()
}

// Hook captures lifecycle callbacks for observing auth changes.
type Hook interface {
	// OnAuthRegistered fires when a new auth is registered.
	OnAuthRegistered(ctx context.Context, auth *Auth)
	// OnAuthUpdated fires when an existing auth changes state.
	OnAuthUpdated(ctx context.Context, auth *Auth)
	// OnResult fires when execution result is recorded.
	OnResult(ctx context.Context, result Result)
}

// NoopHook provides optional hook defaults.
type NoopHook struct{}

// OnAuthRegistered implements Hook.
func (NoopHook) OnAuthRegistered(context.Context, *Auth) {}

// OnAuthUpdated implements Hook.
func (NoopHook) OnAuthUpdated(context.Context, *Auth) {}

// OnResult implements Hook.
func (NoopHook) OnResult(context.Context, Result) {}

// ResultPolicy allows inspecting and mutating an execution result before in-memory quota mutations,
// cooldown persistence, and scheduler/registry publishing.
// Implementations of ResultPolicy must be safe for concurrent use by multiple goroutines.
type ResultPolicy interface {
	ApplyResultPolicy(ctx context.Context, result Result) Result
}

// ResultPolicyFunc enables using a plain function as a ResultPolicy.
type ResultPolicyFunc func(ctx context.Context, result Result) Result

// ApplyResultPolicy calls f(ctx, result).
func (f ResultPolicyFunc) ApplyResultPolicy(ctx context.Context, result Result) Result {
	return f(ctx, result)
}

type resultPolicyHolder struct {
	policy ResultPolicy
}

// Manager orchestrates auth lifecycle, selection, execution, and persistence.
type Manager struct {
	lazyAntigravityCatalog    func(context.Context, string)
	inFlightTracker           *inFlightTracker
	store                     Store
	cooldownStore             CooldownStateStore
	pendingCooldownStateStore CooldownStateStore
	executors                 map[string]ProviderExecutor
	executorRevisions         map[string]uint64
	selector                  Selector
	hook                      *hookChain
	resultPolicy              atomic.Pointer[resultPolicyHolder]
	payloadProvider           atomic.Pointer[payloadProvider]
	noPayloadProvider         payloadProvider
	mu                        sync.RWMutex
	selectorMu                sync.Mutex
	configCooldownMu          sync.Mutex
	syncSchedulerMu           sync.Mutex
	// executionSeq stamps upstream dispatches with a monotonic sequence used
	// to reject cooldown clears from executions dispatched before the cooldown.
	executionSeq                atomic.Uint64
	structuralEpoch             atomic.Uint64
	syncedVersion               atomic.Uint64
	antigravitySuppressionOwner atomic.Uint64
	auths                       map[string]*Auth
	authEpochs                  map[string]uint64
	authChangeWatchers          map[string]map[chan struct{}]struct{}
	scheduler                   *authScheduler
	// startedAt anchors the process-level restart restore boundary across selector rebuilds.
	startedAt time.Time
	// selectorGeneration increments whenever SetSelector replaces m.selector so stale
	// restore confirmations and commit observations from a superseded selector are dropped.
	selectorGeneration atomic.Uint64
	// pluginScheduler runs outside m.mu before falling back to native selection.
	pluginScheduler     PluginScheduler
	homePluginExecutors HomePluginExecutorResolver
	// continuityClock overrides time.Now and timer waiting in unit tests.
	continuityClock continuityClock
	// beforeApplyRegistryProjectionsHook lets tests deterministically interleave
	// registry updates or credential replacement right before projection commit.
	beforeApplyRegistryProjectionsHook func(authID string, regEpoch uint64, retry int)
	// homeRuntimeAuths retains legacy session auth lookups for non-execution callers.
	homeRuntimeAuths map[string]map[string]*Auth
	// homeRuntimeAuthOwners prevents a stale selection from clearing a replacement auth.
	homeRuntimeAuthOwners map[string]map[string]*HomeDispatchSelection
	// homeSessionSelections owns retained Home selections for websocket sessions.
	homeSessionSelections map[string]map[homeSessionSelectionKey]*HomeDispatchSelection
	homeSessionLocks      sync.Map
	homeSessionAliases    homeSessionAliasCache
	// providerOffsets tracks per-model provider rotation state for multi-provider routing.
	providerOffsets             map[string]int
	homeDispatchBundle          atomic.Pointer[HomeDispatchBundle]
	homeInFlightPublisherConfig atomic.Pointer[HomeInFlightPublisherConfig]

	// Retry controls request retry behavior.
	requestRetry        atomic.Int32
	maxRetryCredentials atomic.Int32
	maxRetryInterval    atomic.Int64

	// oauthModelAlias stores global OAuth model alias mappings (alias -> upstream name) keyed by channel.
	oauthModelAlias atomic.Value

	// apiKeyModelRouting atomically publishes per-auth aliases and configured capabilities.
	apiKeyModelRouting atomic.Value

	// modelPoolOffsets tracks per-auth alias pool rotation state keyed by auth ID and pool key.
	modelPoolOffsets map[string]map[string]int

	// runtimeConfig stores the latest application config for request-time decisions.
	// It is initialized in NewManager; never Load() before first Store().
	runtimeConfig atomic.Value

	// Optional HTTP RoundTripper provider injected by host.
	rtProvider RoundTripperProvider

	// Eligibility checks can already hold mu while reading the plugin route.
	pluginRefresherMu sync.RWMutex
	pluginRefresher   PluginAuthRefresher

	// Auto refresh state
	refreshCancel context.CancelFunc
	refreshLoop   *authAutoRefreshLoop
	// refreshJobs retains queued and running jobs across loop restarts under m.mu.
	refreshJobs map[string]*authRefreshJob
	// deferredRefreshLog deduplicates visible refresh deferral logs per credential under m.mu.
	deferredRefreshLog map[string]deferredRefreshLogEntry
	// autoRefreshInFlight counts auto-refresh workers still refreshing or persisting under m.mu.
	autoRefreshInFlight int
	autoRefreshIdleCh   chan struct{}

	// refreshLocks serializes credential refresh and request-auth preparation
	// per auth ID so concurrent refreshes, 401 recoveries, and preparations do
	// not race the same credential.
	refreshLocks sync.Map
	// homePrepareMu guards homePrepareFlights for coalescing concurrent Home
	// snapshot preparations without reading or mutating local auth state.
	homePrepareMu      sync.Mutex
	homePrepareFlights map[string]*homeAuthPrepareFlight
	// persistLocks serializes disk persistence per auth ID and guards against out-of-order writes.
	persistLocks sync.Map
	// authMutationLocks coordinate credential mutations without blocking unrelated readers.
	authMutationLocks      sync.Map
	metadataPersistCancels sync.Map
	metadataSaveGate       sync.Map
	// authLoadGate allows concurrent credential transactions, but excludes whole-store reloads.
	// Mutations acquire one permit; Load acquires all permits before reading the store.
	authLoadGate *semaphore.Weighted
}

// NewManager constructs a manager with optional custom selector and hook.
func NewManager(store Store, selector Selector, hook Hook) *Manager {
	if selector == nil {
		selector = &RoundRobinSelector{}
	}
	if hook == nil {
		hook = NoopHook{}
	}
	startedAt := time.Now()
	if affinitySel, ok := selector.(*SessionAffinitySelector); ok && affinitySel != nil {
		if affinitySel.startedAtOverridden && !affinitySel.startedAt.IsZero() {
			startedAt = affinitySel.startedAt
		} else {
			affinitySel.inheritHostStartedAt(startedAt)
		}
	}
	manager := &Manager{
		inFlightTracker:       newInFlightTracker(),
		store:                 store,
		startedAt:             startedAt,
		authLoadGate:          semaphore.NewWeighted(math.MaxInt64),
		executors:             make(map[string]ProviderExecutor),
		executorRevisions:     make(map[string]uint64),
		selector:              selector,
		hook:                  &hookChain{primary: hook},
		auths:                 make(map[string]*Auth),
		authEpochs:            make(map[string]uint64),
		homeRuntimeAuths:      make(map[string]map[string]*Auth),
		homeRuntimeAuthOwners: make(map[string]map[string]*HomeDispatchSelection),
		homeSessionSelections: make(map[string]map[homeSessionSelectionKey]*HomeDispatchSelection),
		homePrepareFlights:    make(map[string]*homeAuthPrepareFlight),
		providerOffsets:       make(map[string]int),
		modelPoolOffsets:      make(map[string]map[string]int),
	}
	manager.antigravitySuppressionOwner.Store(NextAntigravitySuppressionOwnerID())
	// atomic.Value requires non-nil initial value.
	manager.runtimeConfig.Store(&internalconfig.Config{})
	manager.apiKeyModelRouting.Store(&apiKeyModelRoutingSnapshot{config: &internalconfig.Config{}})
	defaultInFlightConfig, errInFlightConfig := HomeInFlightPublisherConfigFromConfig(internalconfig.DefaultCredentialInFlightConfig())
	if errInFlightConfig == nil {
		manager.ApplyHomeInFlightPublisherConfig(defaultInFlightConfig)
	}
	manager.scheduler = newAuthScheduler(selector)
	return manager
}

// AntigravitySuppressionOwnerID returns the stable non-zero owner identifier
// used to scope Antigravity AICode metadata suppression entries for this manager.
func (m *Manager) AntigravitySuppressionOwnerID() uint64 {
	if m == nil {
		return 0
	}
	if id := m.antigravitySuppressionOwner.Load(); id != 0 {
		return id
	}
	candidate := NextAntigravitySuppressionOwnerID()
	if m.antigravitySuppressionOwner.CompareAndSwap(0, candidate) {
		return candidate
	}
	return m.antigravitySuppressionOwner.Load()
}

type payloadProvider struct {
	owner *Manager
	load  func() *internalconfig.PayloadConfig
}

// SetPayloadProvider registers a non-blocking, concurrency-safe source of
// immutable, sanitized rules. A nil result pins the current configured rules;
// an empty snapshot disables user rules. Passing nil removes the provider.
func (m *Manager) SetPayloadProvider(provider func() *internalconfig.PayloadConfig) {
	if m == nil {
		return
	}
	if provider == nil {
		m.payloadProvider.Store(nil)
		return
	}
	m.payloadProvider.Store(&payloadProvider{load: func() *internalconfig.PayloadConfig {
		if rules := provider(); rules != nil {
			return rules
		}
		if cfg := m.runtimeConfigSnapshot(); cfg != nil {
			return &cfg.Payload
		}
		return nil
	}})
}

// PinPayloadSnapshot binds the rules to an execution, including plugin routes
// that bypass the manager's Execute methods.
func (m *Manager) PinPayloadSnapshot(ctx context.Context, opts *cliproxyexecutor.Options) {
	if m == nil || opts == nil || opts.PayloadSnapshot != nil {
		return
	}
	if cliproxyexecutor.WebsocketInputFromContext(ctx) != nil {
		// Follow-up turns bypass dispatch and must not reuse the initial
		// continuity session or capture a provider that may be replaced.
		opts.WebsocketTurnPayload = m.websocketTurnPayload
	}
	provider := m.payloadProvider.Load()
	if session := continuitySessionFromContext(ctx); session != nil {
		provider = session.requestPayloadProvider(m, provider)
	}
	if provider != nil {
		opts.PayloadSnapshot = provider.load()
	}
}

func (m *Manager) websocketTurnPayload() *internalconfig.PayloadConfig {
	if provider := m.payloadProvider.Load(); provider != nil {
		return provider.load()
	}
	return nil
}

// SetResultPolicy sets an execution result policy invoked before in-memory quota mutations and persistence.
func (m *Manager) SetResultPolicy(policy ResultPolicy) {
	if m == nil {
		return
	}
	if policy == nil {
		m.resultPolicy.Store(nil)
		return
	}
	m.resultPolicy.Store(&resultPolicyHolder{policy: policy})
}

// ResultPolicy returns the current execution result policy, or nil if none is configured.
func (m *Manager) ResultPolicy() ResultPolicy {
	if m == nil {
		return nil
	}
	holder := m.resultPolicy.Load()
	if holder == nil {
		return nil
	}
	return holder.policy
}

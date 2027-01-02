// Package cliproxy provides the core service implementation for the CLI Proxy API.
// It includes service lifecycle management, authentication handling, file watching,
// and integration with various AI service providers through a unified interface.
package cliproxy

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/homeplugins"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/wsrelay"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	sdkpluginstore "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginstore"
)

// Service wraps the proxy server lifecycle so external programs can embed the CLI proxy.
// It manages the complete lifecycle including authentication, file watching, HTTP server,
// and integration with various AI service providers.
type Service struct {
	// cfg holds the current application configuration.
	cfg *config.Config

	// cfgMu protects concurrent access to the configuration.
	cfgMu sync.RWMutex

	// configUpdateMu serializes config updates across watcher + home.
	configUpdateMu sync.Mutex

	// configRuntimeMu orders side-effecting runtime application after config commits.
	configRuntimeMu        sync.RWMutex
	executorRegistrationMu sync.Mutex
	authUpdateMu           sync.Mutex
	authRevisions          map[string]uint64
	authRegWaitMu          sync.Mutex
	authRegWaiters         map[string]chan struct{}
	configSequence         uint64
	appliedRoutingState    *routingRuntimeState

	// proxyPoolPublisher scopes connection-pool fencing to this service, so a reload
	// here never retires config snapshots served by another service.
	proxyPoolPublisher uint64

	// configPath is the path to the configuration file.
	configPath string

	// tokenProvider handles loading token-based clients.
	tokenProvider TokenClientProvider

	// apiKeyProvider handles loading API key-based clients.
	apiKeyProvider APIKeyClientProvider

	// watcherFactory creates file watcher instances.
	watcherFactory WatcherFactory

	// hooks provides lifecycle callbacks.
	hooks Hooks

	// executorWrapper optionally wraps every built-in executor before registration.
	executorWrapper ExecutorWrapper

	// ownedExecutors tracks the service-owned underlying executor per provider
	// so reuse and rebinding decisions survive embedder wrapping.
	// ownedRevisions tracks the manager revision at registration time so
	// external overwrites and removals invalidate the cache.
	ownedExecutors map[string]coreauth.ProviderExecutor
	ownedRevisions map[string]uint64

	// serverOptions contains additional server configuration options.
	serverOptions []api.ServerOption

	// server is the HTTP API server instance.
	server *api.Server

	// pprofServer manages the optional pprof HTTP debug server.
	pprofServer *pprofServer

	// discoveryManager manages local network mDNS / DNS-SD service advertising.
	discoveryManager *discoveryAdvertiserManager

	// kvStoreManaged tracks whether this service instance owns local KVStore lifecycle.
	kvStoreManaged atomic.Bool

	// serverErr channel for server startup/shutdown errors.
	serverErr chan error

	// watcher handles file system monitoring.
	watcher *WatcherWrapper

	// watcherCancel cancels the watcher context.
	watcherCancel context.CancelFunc

	// authUpdates channel for authentication updates.
	authUpdates chan watcher.AuthUpdate

	// authQueueStop cancels the auth update queue processing.
	authQueueStop context.CancelFunc

	// authManager handles legacy authentication operations.
	authManager *sdkAuth.Manager

	// accessManager handles request authentication providers.
	accessManager *sdkaccess.Manager

	// coreManager handles core authentication and execution.
	coreManager *coreauth.Manager

	// copilotCatalogs owns provider-local discovery; protected by cfgMu.
	copilotCatalogs *copilotCatalogRefresher

	// cooldownStateStore persists runtime cooldown state when enabled.
	cooldownStateStore coreauth.CooldownStateStore

	// pluginHost owns dynamic plugin lifecycle and runtime capability adapters.
	pluginHost *pluginhost.Host

	pluginModelRefreshMu               sync.Mutex
	pluginModelRefreshCalls            map[string]*pluginModelRefreshCall
	pluginModelRefreshActive           map[string]chan struct{}
	pluginPendingStaticSync            map[string]map[string]struct{}
	pluginPendingPeerStaticSync        map[string]map[string]struct{}
	pluginPendingAuthCleanup           map[string]map[string]struct{}
	pluginModelRefreshWaiterJoinedHook func(pluginID string)
	pluginModelRefreshQueuedHook       func(pluginID string)
	pluginModelRefreshAfterStaticHook  func(pluginID string)

	// pluginInterceptorHost optionally overrides the PluginInterceptorHost
	// installed on request handlers. Nil means the internal pluginHost is used.
	pluginInterceptorHost handlers.PluginInterceptorHost

	// shutdownOnce ensures shutdown teardown runs only once.
	shutdownOnce sync.Once

	// shutdownRefreshWaiters counts concurrent Shutdown calls waiting for auto-refresh saves.
	shutdownRefreshWaiters atomic.Int32

	// shutdownCleanupStarted records whether one-time shutdown teardown has begun.
	shutdownCleanupStarted atomic.Bool

	// usageManager optionally overrides usage.DefaultManager() for isolated testing.
	usageManager *usage.Manager

	// usageDrainTimeout bounds waiting for queued usage records to drain during Shutdown.
	// Zero or negative values fall back to defaultUsageDrainTimeout.
	usageDrainTimeout time.Duration

	// usageDrainWaitHook, if set by tests, runs after stopping the usage manager
	// and before waiting for queued usage records to finish draining.
	usageDrainWaitHook func()

	// wsGateway manages websocket Gemini providers.
	wsGateway *wsrelay.Manager

	homeLifecycleMu              sync.Mutex
	homeOwnershipMu              sync.Mutex
	homeConfigCommitMu           sync.Mutex
	homeConfigStageHook          func()
	homeConfigCommitHook         func()
	homeConfigRuntimeHook        func()
	applyPprofConfigContextFn    func(context.Context, *config.Config) bool
	updateServerClientsContextFn func(context.Context, *config.Config) bool
	homeSupervisor               *homeSubscriberSupervisor
	homeMu                       sync.Mutex
	homeGeneration               uint64
	homeClient                   *home.Client
	homeRegistry                 *executionregistry.Registry
	homeDispatchBundle           *coreauth.HomeDispatchBundle
	homeDrainBound               time.Duration
	homeCancel                   context.CancelFunc
	runCancel                    context.CancelFunc
	homeLogForwarder             homeLogForwarder
	homeLogForwarderClient       *home.Client
	homePluginSyncMu             sync.Mutex
	homePluginSyncKey            string
	homePluginSyncFetch          func(context.Context, sdkpluginstore.PluginSyncRequest) (sdkpluginstore.PluginSyncResponse, error)
	homePluginDeleteTask         func(context.Context, *config.Config, home.PluginTask) homeplugins.SyncReport
	antigravityProbeWg           sync.WaitGroup
	// antigravityContext is protected by cfgMu and owns background model probes.
	antigravityContext       context.Context
	antigravityProbeMu       sync.Mutex
	antigravityAccountProbes map[string]map[*antigravityAccountProbe]struct{}
	antigravityRefreshWake   chan struct{}
	// antigravityRefreshPending is protected by antigravityProbeMu. Each entry
	// owns one worker and at most one queued snapshot shared by all probe entry
	// points. A nil value means the worker is running without a queued successor.
	antigravityRefreshPending map[string]*antigravityModelRefreshRequest
	antigravityPersistPending map[string]*antigravityHintPersistRequest
	antigravityPersistActive  map[string]*antigravityHintPersistRequest
	// Antigravity published snapshot provenance and removal/disable fences owned by
	// this Service instance; protected by antigravityCapabilityMu.
	antigravityPublishedSnapshots map[string]antigravityPublishedSnapshotRef
	antigravityRemovedEpochs      map[string]antigravityRemovedEpochEntry
	antigravitySnapshotsClosed    bool
	antigravitySuppressionOwner   atomic.Uint64
	// liveModels holds the models each OAuth credential's provider reported
	// that the model catalog does not list, and the schedule of those reads.
	liveModels liveModelState
}

// SetResultPolicy sets an execution result policy on the underlying core auth manager.
func (s *Service) SetResultPolicy(policy coreauth.ResultPolicy) {
	if s == nil || s.coreManager == nil {
		return
	}
	s.coreManager.SetResultPolicy(policy)
}

// ResultPolicy returns the execution result policy configured on the core auth manager.
func (s *Service) ResultPolicy() coreauth.ResultPolicy {
	if s == nil || s.coreManager == nil {
		return nil
	}
	return s.coreManager.ResultPolicy()
}

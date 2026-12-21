package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/quotaforecast"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/redisqueue"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/requestlog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagehistory"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const defaultUsageDrainTimeout = 5 * time.Second

// Run starts the service and blocks until the context is cancelled or the server stops.
// It initializes all components including authentication, file watching, HTTP server,
// and starts processing requests. The method blocks until the context is cancelled.
//
// Parameters:
//   - ctx: The context for controlling the service lifecycle
//
// Returns:
//   - error: An error if the service fails to start or run
func (s *Service) Run(ctx context.Context) error {
	if s == nil {
		return fmt.Errorf("cliproxy: service is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, runCancel := context.WithCancel(ctx)
	s.cfgMu.Lock()
	s.antigravityContext = ctx
	s.cfgMu.Unlock()
	s.homeMu.Lock()
	s.runCancel = runCancel
	s.homeMu.Unlock()
	defer func() {
		runCancel()
		s.homeMu.Lock()
		if s.runCancel != nil {
			s.runCancel = nil
		}
		s.homeMu.Unlock()
	}()

	s.startModelCatalogUpdaters(ctx)

	s.usageMgr().Start(ctx)
	cfg := s.currentConfig()
	homeEnabled := cfg != nil && cfg.Home.Enabled
	if homeEnabled {
		s.cfgMu.Lock()
		forceHomeRuntimeConfig(s.cfg)
		cfg = s.cfg
		s.cfgMu.Unlock()
		s.applyKVStoreConfig(cfg)
		redisqueue.SetUsageStatisticsEnabled(true)
	}

	defer func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer shutdownCancel()
		if errShutdown := s.Shutdown(shutdownCtx); errShutdown != nil {
			log.Errorf("service shutdown returned error: %v", errShutdown)
		}
	}()

	if !homeEnabled {
		if errEnsureAuthDir := s.ensureAuthDir(); errEnsureAuthDir != nil {
			return errEnsureAuthDir
		}
		s.applyKVStoreConfig(cfg)
	}

	s.applyRetryConfig(cfg)
	s.configureCooldownStateStore(cfg)

	s.registerPluginAuthParser()
	if s.coreManager != nil && !homeEnabled {
		if errLoad := s.coreManager.Load(ctx); errLoad != nil {
			log.Warnf("failed to load auth store: %v", errLoad)
		}
		s.registerConfigAPIKeyAuths(coreauth.WithSkipPersist(ctx), cfg)
		if cfg != nil && cfg.SaveCooldownStatus {
			if errRestoreCooldown := s.coreManager.RestoreCooldownStates(ctx); errRestoreCooldown != nil {
				log.Warnf("failed to restore cooldown state: %v", errRestoreCooldown)
			}
		}
		// Register the models of stored credentials before the server listens. The
		// watcher's first scan registers them too, but only after the port is open,
		// and a request in between gets "unknown provider for model".
		s.runModelRegistrationBatch(ctx, s.normalizeStoredCredentials(ctx, cfg))
		s.registerAvailableExecutors(ctx, executorRegistrationOptions{
			includeBaseline: true,
			auths:           s.coreManager.List(),
		})
		interval := 15 * time.Minute
		s.coreManager.StartAutoRefresh(ctx, interval)
		log.Infof("core auth auto-refresh started (interval=%s)", interval)
		quotaforecast.Default().Start(ctx, s.coreManager)
		usage.RegisterNamedPlugin("request-log", requestlog.Default())
		requestlog.Default().Start(ctx, s.coreManager)
		usage.RegisterNamedPlugin("usage-history", usagehistory.Default())
		usagehistory.Default().Start(ctx, s.coreManager)
	}

	if !homeEnabled {
		s.startCopilotCatalogRefresh(ctx)
		tokenResult, err := s.tokenProvider.Load(ctx, cfg)
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		if tokenResult == nil {
			tokenResult = &TokenClientResult{}
		}

		apiKeyResult, err := s.apiKeyProvider.Load(ctx, cfg)
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		if apiKeyResult == nil {
			apiKeyResult = &APIKeyClientResult{}
		}
	}

	// legacy clients removed; no caches to refresh

	s.ensureWebsocketGateway()
	if homeEnabled {
		s.registerAvailableExecutors(ctx, executorRegistrationOptions{
			includeBaseline: true,
		})
		// Home mode does not expose in-process Redis RESP usage output; usage is forwarded to home instead.
		redisqueue.SetEnabled(true)
	}

	// handlers no longer depend on legacy clients; pass nil slice initially
	s.server = api.NewServer(cfg, s.coreManager, s.accessManager, s.configPath, s.serverOptions...)
	s.syncPluginRuntimeConfig(ctx)
	if homeEnabled {
		s.configRuntimeMu.Lock()
		s.syncPluginModelRuntime(ctx)
		s.configRuntimeMu.Unlock()
	}

	if s.authManager == nil {
		s.authManager = newDefaultAuthManager()
	}

	if homeEnabled {
		s.startHomeSubscriber(ctx)
	}

	if s.server != nil && s.wsGateway != nil {
		s.server.AttachWebsocketRoute(s.wsGateway.Path(), s.wsGateway.Handler())
		s.server.SetWebsocketAuthChangeHandler(func(oldEnabled, newEnabled bool) {
			if oldEnabled == newEnabled {
				return
			}
			if !oldEnabled && newEnabled {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if errStop := s.wsGateway.Stop(ctx); errStop != nil {
					log.Warnf("failed to reset websocket connections after ws-auth change %t -> %t: %v", oldEnabled, newEnabled, errStop)
					return
				}
				log.Debugf("ws-auth enabled; existing websocket sessions terminated to enforce authentication")
				return
			}
			log.Debugf("ws-auth disabled; existing websocket sessions remain connected")
		})
	}

	if s.hooks.OnBeforeStart != nil {
		s.hooks.OnBeforeStart(s.currentConfig())
	}

	s.serverErr = make(chan error, 1)
	go func() {
		if errStart := s.server.Start(); errStart != nil {
			s.serverErr <- errStart
		} else {
			s.serverErr <- nil
		}
	}()

	time.Sleep(100 * time.Millisecond)
	if currentCfg := s.currentConfig(); currentCfg != nil {
		fmt.Printf("API server started successfully on: %s:%d\n", currentCfg.Host, currentCfg.Port)
	}

	s.configRuntimeMu.Lock()
	currentCfg := s.currentConfig()
	s.applyPprofConfig(currentCfg)
	s.applyDiscoveryConfig(currentCfg)
	s.configRuntimeMu.Unlock()

	if s.hooks.OnAfterStart != nil {
		s.hooks.OnAfterStart(s)
	}

	if !homeEnabled {
		var watcherWrapper *WatcherWrapper
		reloadCallback := func(newCfg *config.Config) { s.applyWatcherConfigUpdate(newCfg) }

		authDir := ""
		if currentCfg := s.currentConfig(); currentCfg != nil {
			authDir = currentCfg.AuthDir
		}
		watcherWrapper, errCreate := s.watcherFactory(s.configPath, authDir, reloadCallback)
		if errCreate != nil {
			return fmt.Errorf("cliproxy: failed to create watcher: %w", errCreate)
		}
		s.setWatcher(watcherWrapper)
		s.ensureAuthUpdateQueue(ctx)
		if s.authUpdates != nil {
			watcherWrapper.SetAuthUpdateQueue(s.authUpdates)
		}
		watcherWrapper.SetConfig(s.currentConfig())
		s.registerPluginAuthParser()

		watcherCtx, watcherCancel := context.WithCancel(context.Background())
		s.cfgMu.Lock()
		s.watcherCancel = watcherCancel
		s.cfgMu.Unlock()
		if errStart := watcherWrapper.Start(watcherCtx); errStart != nil {
			return fmt.Errorf("cliproxy: failed to start watcher: %w", errStart)
		}
		log.Info("file watcher started for config and auth directory changes")
		s.configRuntimeMu.Lock()
		s.syncPluginModelRuntime(ctx)
		s.configRuntimeMu.Unlock()
	}

	s.registerModelRefreshCallback()
	if !homeEnabled {
		go s.runAntigravityModelRefresh(ctx)
	}

	select {
	case <-ctx.Done():
		log.Debug("service context cancelled, shutting down...")
		return ctx.Err()
	case errServer := <-s.serverErr:
		return errServer
	}
}

// Shutdown stops background workers and immediately closes the HTTP server.
// It ensures all resources are properly cleaned up and connections are closed.
// The shutdown is idempotent and can be called multiple times safely.
//
// Parameters:
//   - ctx: The context for controlling the shutdown timeout
//
// Returns:
//   - error: An error if shutdown fails
func (s *Service) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var refreshErr error
	if s.coreManager != nil {
		s.shutdownRefreshWaiters.Add(1)
		errStopRefresh := s.coreManager.StopAutoRefreshContext(ctx)
		if errStopRefresh != nil {
			log.Errorf("failed to stop auth auto-refresh: %v", errStopRefresh)
			refreshErr = errStopRefresh
			if s.shutdownRefreshWaiters.Add(-1) > 0 || !s.shutdownCleanupStarted.CompareAndSwap(false, true) {
				return refreshErr
			}
		} else {
			s.shutdownRefreshWaiters.Add(-1)
		}
	}

	var shutdownErr error
	s.shutdownOnce.Do(func() {
		s.shutdownCleanupStarted.Store(true)

		s.homeMu.Lock()
		runCancel := s.runCancel
		s.homeMu.Unlock()
		if runCancel != nil {
			runCancel()
		}
		s.cfgMu.RLock()
		catalogs := s.copilotCatalogs
		s.cfgMu.RUnlock()
		if catalogs != nil {
			catalogs.cancel()
			select {
			case <-catalogs.done:
			case <-ctx.Done():
				shutdownErr = ctx.Err()
			}
		}

		s.homeLifecycleMu.Lock()
		if supervisor := s.homeSupervisor; supervisor != nil {
			s.homeConfigCommitMu.Lock()
			supervisor.cancel()
			s.homeConfigCommitMu.Unlock()
			<-supervisor.done
		}
		s.homeMu.Lock()
		homeCancel := s.homeCancel
		homeClient := s.homeClient
		homeRegistry := s.homeRegistry
		homeDispatchBundle := s.homeDispatchBundle
		homeForwarder := s.homeLogForwarder
		homeForwarderClient := s.homeLogForwarderClient
		s.homeGeneration++
		s.homeCancel = nil
		s.homeClient = nil
		s.homeRegistry = nil
		s.homeDispatchBundle = nil
		s.homeDrainBound = 0
		s.homeLogForwarder = nil
		s.homeLogForwarderClient = nil
		s.homeMu.Unlock()
		if s.coreManager != nil {
			s.coreManager.ClearHomeDispatchBundle(homeDispatchBundle)
		}
		home.ClearCurrentIf(homeClient)
		if homeCancel != nil {
			homeCancel()
		}
		if homeRegistry != nil {
			if errClose := homeRegistry.Close(); errClose != nil {
				log.WithError(errClose).Warn("failed to close Home execution registry during shutdown")
			}
		}
		if homeClient != nil {
			homeClient.Close()
		}
		if homeForwarder != nil {
			if homeForwarderClient == homeClient {
				homeForwarder.Deactivate(homeClient)
			}
			homeForwarder.Stop()
		}
		s.homeLifecycleMu.Unlock()

		// legacy refresh loop removed; only stopping core auth manager below

		s.cfgMu.RLock()
		watcherCancel := s.watcherCancel
		s.cfgMu.RUnlock()
		if watcherCancel != nil {
			watcherCancel()
		}
		if watcher := s.currentWatcher(); watcher != nil {
			if err := watcher.Stop(); err != nil {
				log.Errorf("failed to stop file watcher: %v", err)
				shutdownErr = errors.Join(shutdownErr, err)
			}
		}
		if s.wsGateway != nil {
			if err := s.wsGateway.Stop(ctx); err != nil {
				log.Errorf("failed to stop websocket gateway: %v", err)
				if shutdownErr == nil {
					shutdownErr = err
				}
			}
		}
		if s.authQueueStop != nil {
			s.authQueueStop()
			s.authQueueStop = nil
		}

		if errShutdownPprof := s.shutdownPprof(ctx); errShutdownPprof != nil {
			log.Errorf("failed to stop pprof server: %v", errShutdownPprof)
			if shutdownErr == nil {
				shutdownErr = errShutdownPprof
			}
		}

		if errShutdownDiscovery := s.shutdownDiscovery(); errShutdownDiscovery != nil {
			log.Errorf("failed to stop discovery advertiser: %v", errShutdownDiscovery)
			if shutdownErr == nil {
				shutdownErr = errShutdownDiscovery
			}
		}

		// no legacy clients to persist

		if s.server != nil {
			if errStop := s.server.Stop(ctx); errStop != nil {
				log.Errorf("error stopping API server: %v", errStop)
				if shutdownErr == nil {
					shutdownErr = errStop
				}
			}
		}

		// In-flight requests have published their usage. Drain the queue into every
		// usage sink before the sinks write their last state and before plugin sinks
		// are torn down.
		usageDrained := s.stopAndDrainUsage(ctx)
		quotaforecast.Default().Stop(ctx)
		requestlog.Default().Stop(ctx)
		usagehistory.Default().Stop(ctx)

		if s.pluginHost != nil {
			sdktranslator.SetPluginHooks(nil)
			sdkAuth.RegisterPluginAuthParser(nil)
			if watcher := s.currentWatcher(); watcher != nil {
				watcher.SetPluginAuthParser(nil)
			}
			if usageDrained {
				s.pluginHost.ApplyConfig(ctx, &config.Config{})
				s.pluginHost.RegisterModels(ctx, registry.GetGlobalRegistry())
				s.registerAvailableExecutors(ctx, executorRegistrationOptions{
					includePlugins: true,
				})
				s.pluginHost.RegisterFrontendAuthProviders()
				s.pluginHost.ShutdownAllContext(ctx)
			} else {
				// Usage drain exhausted its budget while a consumer call or replay was
				// still active. Detach plugins immediately so Shutdown does not wait
				// indefinitely on the same stuck call under an unbounded caller ctx.
				detachCtx, cancelDetach := context.WithCancel(ctx)
				cancelDetach()
				s.pluginHost.ShutdownAllContext(detachCtx)
				s.pluginHost.RegisterModels(ctx, registry.GetGlobalRegistry())
				s.registerAvailableExecutors(ctx, executorRegistrationOptions{
					includePlugins: true,
				})
				s.pluginHost.RegisterFrontendAuthProviders()
			}
			if s.accessManager != nil {
				s.accessManager.SetProviders(sdkaccess.RegisteredProviders())
			}
		}

		if errShutdownKV := s.shutdownKVStore(); errShutdownKV != nil {
			log.Errorf("failed to stop local kv store: %v", errShutdownKV)
			if shutdownErr == nil {
				shutdownErr = errShutdownKV
			}
		}

		s.shutdownAntigravitySnapshotTracking()
		helps.RetireProxyPoolPublisher(s.proxyPoolPublisher)
	})
	return errors.Join(refreshErr, shutdownErr)
}

func (s *Service) usageMgr() *usage.Manager {
	if s != nil && s.usageManager != nil {
		return s.usageManager
	}
	return usage.DefaultManager()
}

func (s *Service) stopAndDrainUsage(ctx context.Context) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	mgr := s.usageMgr()
	mgr.Stop()
	done := mgr.Done()
	if s != nil && s.usageDrainWaitHook != nil {
		s.usageDrainWaitHook()
	}

	select {
	case <-done:
		if s == nil || s.pluginHost == nil || !s.pluginHost.HasPendingUsage() {
			return true
		}
	default:
	}

	timeout := defaultUsageDrainTimeout
	if s != nil && s.usageDrainTimeout > 0 {
		timeout = s.usageDrainTimeout
	}
	drainCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	select {
	case <-done:
	case <-drainCtx.Done():
		log.Warnf("usage queue drain did not complete before shutdown deadline: %v", drainCtx.Err())
		return false
	}

	if s != nil && s.pluginHost != nil {
		if !s.pluginHost.DrainUsageContext(drainCtx) {
			log.Warnf("plugin usage replay drain did not complete before shutdown deadline: %v", drainCtx.Err())
			return false
		}
	}
	return true
}

// normalizeStoredCredentials applies the watcher's file synthesis to the
// credentials the store loaded from top-level files in the auth directory,
// and returns them. Every store keeps fields such as excluded_models,
// plan_type, and model_aliases in metadata only, and model registration reads
// them from attributes, which the watcher fills on its first scan. The
// Postgres, git, and object stores mirror their credentials into the auth
// directory, so they are normalized the same way. A credential that is not
// returned waits for the watcher's first scan, as it did before.
func (s *Service) normalizeStoredCredentials(ctx context.Context, cfg *config.Config) []*coreauth.Auth {
	if s == nil || s.coreManager == nil || cfg == nil {
		return nil
	}
	authDir, errResolve := util.ResolveAuthDir(cfg.AuthDir)
	if errResolve != nil {
		log.Warnf("skipping startup credential normalization: %v", errResolve)
		return nil
	}
	var parser synthesizer.PluginAuthParser
	if s.pluginHost != nil {
		parser = s.pluginHost
	}
	synthesisCtx := &synthesizer.SynthesisContext{
		Config:           cfg,
		AuthDir:          authDir,
		Now:              time.Now(),
		IDGenerator:      synthesizer.NewStableIDGenerator(),
		PluginAuthParser: parser,
	}
	updateCtx := coreauth.WithDeferredAPIKeyModelAliasRebuild(coreauth.WithSkipPersist(ctx))
	defer s.coreManager.RefreshAPIKeyModelAlias()
	seenPaths := make(map[string]struct{})
	normalizedIDs := make(map[string]struct{})
	for _, stored := range s.coreManager.List() {
		if stored == nil || coreauth.IsConfigAPIKeyAuth(stored) {
			continue
		}
		path := stored.Attributes[coreauth.AttributePath]
		if !synthesizer.IsTopLevelAuthFile(authDir, path) {
			continue
		}
		if _, seen := seenPaths[path]; seen {
			continue
		}
		seenPaths[path] = struct{}{}
		data, errRead := readStartupAuthFile(path)
		if errRead != nil {
			log.Debugf("skipping startup normalization of %s: %v", path, errRead)
			continue
		}
		synthesized, errSynthesize := synthesizer.SynthesizeAuthFile(synthesisCtx, path, data)
		if errSynthesize != nil {
			log.Debugf("skipping startup normalization of %s: %v", path, errSynthesize)
			continue
		}
		for _, auth := range synthesized {
			// Only refresh credentials the store loaded; the watcher's first scan
			// still owns adding new ones.
			if auth == nil {
				continue
			}
			loaded, ok := s.coreManager.GetByID(auth.ID)
			if !ok {
				continue
			}
			// The synthesizer marks every credential as file-backed. Keep the
			// store's own source_backend until the watcher's first scan applies.
			if backend := loaded.Attributes[coreauth.AttributeSourceBackend]; backend != "" {
				auth.Attributes[coreauth.AttributeSourceBackend] = backend
			}
			// prepareCoreAuthForModelRegistration returns the unchanged credential
			// when the update fails, or when the manager rejects the snapshot
			// because the file changed after the read. Check that the file still
			// matches the snapshot and that the attributes landed.
			if applied := s.prepareCoreAuthForModelRegistration(updateCtx, auth); auth.FileSnapshotMatchesDisk() && hasAttributes(applied, auth.Attributes) {
				normalizedIDs[applied.ID] = struct{}{}
			}
		}
	}
	normalized := make([]*coreauth.Auth, 0, len(normalizedIDs))
	for _, auth := range s.coreManager.List() {
		if auth == nil {
			continue
		}
		if _, ok := normalizedIDs[auth.ID]; ok {
			normalized = append(normalized, auth)
		}
	}
	return normalized
}

// readStartupAuthFile reads an auth file for startup normalization. Tests
// replace it to simulate a file that changes after the read.
var readStartupAuthFile = os.ReadFile

func hasAttributes(auth *coreauth.Auth, want map[string]string) bool {
	if auth == nil {
		return false
	}
	for key, value := range want {
		if auth.Attributes[key] != value {
			return false
		}
	}
	return true
}

func (s *Service) ensureAuthDir() error {
	cfg := s.currentConfig()
	authDir := ""
	if cfg != nil {
		authDir = cfg.AuthDir
	}
	info, err := os.Stat(authDir)
	if err != nil {
		if os.IsNotExist(err) {
			if mkErr := os.MkdirAll(authDir, 0o755); mkErr != nil {
				return fmt.Errorf("cliproxy: failed to create auth directory %s: %w", authDir, mkErr)
			}
			log.Infof("created missing auth directory: %s", authDir)
			return nil
		}
		return fmt.Errorf("cliproxy: error checking auth directory %s: %w", authDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("cliproxy: auth path exists but is not a directory: %s", authDir)
	}
	return nil
}

// startModelCatalogUpdaters applies the same catalog policy for SDK and CLI users.
func (s *Service) startModelCatalogUpdaters(ctx context.Context) {
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	proxyURL := ""
	if cfg != nil {
		registry.StartModelCatalogUpdatersWithProxyProvider(ctx, cfg.Models, cfg.Home.Enabled, s.currentProxyURL)
		proxyURL = cfg.ProxyURL
	}
	executor.StartXAIVersionUpdater(ctx, proxyURL)
	sdkAuth.StartAntigravityVersionUpdaterWithProxyProvider(ctx, s.currentProxyURL)
}

func (s *Service) currentProxyURL() string {
	cfg := s.currentConfig()
	if cfg == nil {
		return ""
	}
	return cfg.ProxyURL
}

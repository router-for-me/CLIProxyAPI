package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

var (
	// ErrInvalidPluginID reports a malformed plugin identifier.
	ErrInvalidPluginID = pluginhost.ErrInvalidPluginID
	// ErrPluginNotFound reports a plugin that does not exist or is disabled.
	ErrPluginNotFound = pluginhost.ErrPluginNotFound
	// ErrPluginFused reports a plugin that is currently fused after a panic.
	ErrPluginFused = pluginhost.ErrPluginFused
)

// PluginModelRefreshResult summarizes one plugin model registration refresh.
type PluginModelRefreshResult = pluginhost.PluginModelRefreshResult

type pluginModelRefreshCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	result  PluginModelRefreshResult
	err     error
}

// RefreshPluginModels re-synchronizes static and per-auth model registrations for a
// single running plugin into the global ModelRegistry and refreshes scheduler state
// without modifying config.yaml, restarting plugin processes, or forcing OAuth token
// refreshes. Concurrent calls for the same pluginID are coalesced.
func (s *Service) RefreshPluginModels(ctx context.Context, pluginID string) (PluginModelRefreshResult, error) {
	pluginID = strings.TrimSpace(pluginID)
	if !pluginhost.ValidatePluginID(pluginID) {
		return PluginModelRefreshResult{}, ErrInvalidPluginID
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return PluginModelRefreshResult{}, errCtx
	}
	if s == nil || s.pluginHost == nil || s.coreManager == nil {
		return PluginModelRefreshResult{}, ErrPluginNotFound
	}

	s.pluginModelRefreshMu.Lock()
	if s.pluginModelRefreshCalls == nil {
		s.pluginModelRefreshCalls = make(map[string]*pluginModelRefreshCall)
	}
	if s.pluginModelRefreshActive == nil {
		s.pluginModelRefreshActive = make(map[string]chan struct{})
	}
	call, exists := s.pluginModelRefreshCalls[pluginID]
	if exists {
		call.waiters++
		joinHook := s.pluginModelRefreshWaiterJoinedHook
		s.pluginModelRefreshMu.Unlock()
		if joinHook != nil {
			joinHook(pluginID)
		}
		return s.waitForPluginModelRefreshCall(ctx, pluginID, call)
	}

	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	call = &pluginModelRefreshCall{
		done:    make(chan struct{}),
		cancel:  cancel,
		waiters: 1,
	}
	prevActive := s.pluginModelRefreshActive[pluginID]
	finished := make(chan struct{})
	s.pluginModelRefreshCalls[pluginID] = call
	s.pluginModelRefreshActive[pluginID] = finished
	s.pluginModelRefreshMu.Unlock()

	go func() {
		var (
			res    PluginModelRefreshResult
			errRun error
		)
		defer func() {
			if recovered := recover(); recovered != nil {
				errRun = fmt.Errorf("cliproxy: plugin %s model refresh panicked: %v", pluginID, recovered)
			}
			// Publish call result immediately so callers unblock without waiting
			// on any canceled predecessor still unwinding.
			s.pluginModelRefreshMu.Lock()
			call.result = res
			call.err = errRun
			if s.pluginModelRefreshCalls[pluginID] == call {
				delete(s.pluginModelRefreshCalls, pluginID)
			}
			close(call.done)
			cancel()
			s.pluginModelRefreshMu.Unlock()

			// Preserve the per-plugin serialization chain across consecutive
			// cancellations: never release finished until prevActive has fully
			// exited so subsequent refreshes cannot run concurrently with an
			// unwinding predecessor.
			if prevActive != nil {
				<-prevActive
			}
			s.pluginModelRefreshMu.Lock()
			if s.pluginModelRefreshActive[pluginID] == finished {
				delete(s.pluginModelRefreshActive, pluginID)
			}
			close(finished)
			s.pluginModelRefreshMu.Unlock()
		}()
		// Wait for any previously canceled execution for the same pluginID to exit
		// completely before starting a new refresh so stale commits cannot overwrite
		// newer results.
		if prevActive != nil {
			s.pluginModelRefreshMu.Lock()
			queuedHook := s.pluginModelRefreshQueuedHook
			s.pluginModelRefreshMu.Unlock()
			if queuedHook != nil {
				queuedHook(pluginID)
			}
			select {
			case <-prevActive:
			case <-runCtx.Done():
				errRun = runCtx.Err()
				return
			}
		}
		res, errRun = s.refreshPluginModelsOnce(runCtx, pluginID)
	}()

	return s.waitForPluginModelRefreshCall(ctx, pluginID, call)
}

func (s *Service) waitForPluginModelRefreshCall(ctx context.Context, pluginID string, call *pluginModelRefreshCall) (PluginModelRefreshResult, error) {
	select {
	case <-call.done:
		return call.result, call.err
	case <-ctx.Done():
		s.pluginModelRefreshMu.Lock()
		select {
		case <-call.done:
			res, errCall := call.result, call.err
			s.pluginModelRefreshMu.Unlock()
			return res, errCall
		default:
		}
		call.waiters--
		if call.waiters <= 0 {
			if s.pluginModelRefreshCalls[pluginID] == call {
				delete(s.pluginModelRefreshCalls, pluginID)
			}
			call.cancel()
		}
		s.pluginModelRefreshMu.Unlock()
		return PluginModelRefreshResult{}, ctx.Err()
	}
}

// RefreshEnabledPluginModels refreshes model registrations for every currently active,
// non-fused plugin without mutating config.yaml or forcing OAuth credential refreshes.
func (s *Service) RefreshEnabledPluginModels(ctx context.Context) ([]PluginModelRefreshResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return nil, errCtx
	}
	if s == nil || s.pluginHost == nil || s.coreManager == nil {
		return []PluginModelRefreshResult{}, nil
	}

	cfg := s.currentConfig()
	pluginIDs := s.pluginHost.EnabledPluginIDs()
	results := make([]PluginModelRefreshResult, 0, len(pluginIDs))
	var errs []error
	for _, pluginID := range pluginIDs {
		if cfg != nil {
			if item, exists := cfg.Plugins.Configs[pluginID]; exists && !pluginInstanceEnabledForService(item) {
				continue
			}
		}
		res, errRefresh := s.RefreshPluginModels(ctx, pluginID)
		if errRefresh != nil {
			if errors.Is(errRefresh, ErrPluginNotFound) || errors.Is(errRefresh, ErrPluginFused) {
				continue
			}
			if ctx.Err() != nil {
				return results, ctx.Err()
			}
			errs = append(errs, fmt.Errorf("plugin %s: %w", pluginID, errRefresh))
			continue
		}
		results = append(results, res)
	}
	return results, errors.Join(errs...)
}

func (s *Service) refreshPluginModelsOnce(ctx context.Context, pluginID string) (PluginModelRefreshResult, error) {
	if errCtx := ctx.Err(); errCtx != nil {
		return PluginModelRefreshResult{}, errCtx
	}
	if s == nil || s.pluginHost == nil || s.coreManager == nil {
		return PluginModelRefreshResult{}, ErrPluginNotFound
	}

	s.configRuntimeMu.RLock()
	defer s.configRuntimeMu.RUnlock()

	if errCtx := ctx.Err(); errCtx != nil {
		return PluginModelRefreshResult{}, errCtx
	}

	if cfg := s.currentConfig(); cfg != nil {
		if item, exists := cfg.Plugins.Configs[pluginID]; exists && !pluginInstanceEnabledForService(item) {
			return PluginModelRefreshResult{}, ErrPluginNotFound
		}
	}

	registrationCtx := coreauth.WithSkipPersist(ctx)
	reg := registry.GetGlobalRegistry()
	staticRes, errStatic := s.pluginHost.RefreshPluginStaticModels(
		registrationCtx,
		pluginID,
		s.coreManager,
		reg,
		func(fn func()) {
			s.executorRegistrationMu.Lock()
			defer s.executorRegistrationMu.Unlock()
			fn()
		},
	)
	if errStatic != nil {
		return PluginModelRefreshResult{}, errStatic
	}

	// Persist pending provider sets before any subsequent cancellation check so a
	// canceled or partially failed refresh retries credential reconciliation on the
	// next refresh even after old static metadata has already been deleted.
	pendingStaticProviders, pendingAuthCleanupProviders := s.mergePendingPluginModelCleanup(
		pluginID,
		staticRes.StaticAppendProviders,
		staticRes.PreviousAuthModelProviders,
	)

	s.pluginModelRefreshMu.Lock()
	afterStaticHook := s.pluginModelRefreshAfterStaticHook
	s.pluginModelRefreshMu.Unlock()
	if afterStaticHook != nil {
		afterStaticHook(pluginID)
	}
	if errCtx := registrationCtx.Err(); errCtx != nil {
		return PluginModelRefreshResult{}, errCtx
	}

	ownedAuthProviders := make(map[string]struct{}, len(staticRes.AuthModelProviders))
	for provider := range staticRes.AuthModelProviders {
		if s.pluginHost.AuthModelProviderOwnedBy(pluginID, provider) {
			ownedAuthProviders[provider] = struct{}{}
		}
	}
	cleanupAuthProviders := make(map[string]struct{}, len(pendingAuthCleanupProviders))
	for provider := range pendingAuthCleanupProviders {
		if s.pluginHost.AuthModelProviderOwner(provider) == "" {
			cleanupAuthProviders[provider] = struct{}{}
		}
	}
	effectiveStaticAppendProviders := make(map[string]struct{}, len(pendingStaticProviders))
	for provider := range pendingStaticProviders {
		owner := s.pluginHost.AuthModelProviderOwner(provider)
		if owner != "" && owner != pluginID {
			continue
		}
		effectiveStaticAppendProviders[provider] = struct{}{}
	}

	ownerCache := make(map[string]string)
	providerOwner := func(providerKey string) string {
		if providerKey == "" {
			return ""
		}
		if owner, cached := ownerCache[providerKey]; cached {
			return owner
		}
		owner := s.pluginHost.AuthModelProviderOwner(providerKey)
		ownerCache[providerKey] = owner
		return owner
	}

	matchesPluginAuth := func(a *coreauth.Auth) (isAuthModel bool, isCleanup bool, isStaticAppend bool) {
		if a == nil || a.ID == "" {
			return false, false, false
		}
		authModelKey := resolvedAuthModelProviderKey(a)
		staticAppendKey := resolvedStaticAppendProviderKey(a)
		if authModelKey != "" {
			if _, ok := ownedAuthProviders[authModelKey]; ok {
				isAuthModel = true
			} else if _, ok := cleanupAuthProviders[authModelKey]; ok {
				isCleanup = true
			}
		}
		if !isAuthModel && staticAppendKey != "" {
			if _, ok := effectiveStaticAppendProviders[staticAppendKey]; ok {
				// Never trigger generic registration on credentials whose ModelsForAuth
				// is owned by another plugin.
				if owner := providerOwner(authModelKey); owner == "" || owner == pluginID {
					isStaticAppend = true
				}
			}
		}
		return isAuthModel, isCleanup, isStaticAppend
	}

	registrationOptsFor := func(isAuthModel bool) authModelRegistrationOptions {
		if isAuthModel {
			return authModelRegistrationOptions{allowPluginModelsForID: pluginID}
		}
		return authModelRegistrationOptions{forbidPluginModels: true}
	}

	auths := s.coreManager.List()
	var (
		registeredGen       sync.Map
		refreshedMu         sync.Mutex
		refreshedAuthIDs    = make(map[string]struct{})
		authModelClientIDs  = make(map[string]struct{})
		staticAppendClients = make(map[string]*coreauth.Auth)
		authErrByID         = make(map[string]error)
		tasks               = make([]modelRegistrationTask, 0)
	)
	for _, item := range auths {
		isAuthModel, isCleanup, isStaticAppend := matchesPluginAuth(item)
		if !isAuthModel && !isCleanup && !isStaticAppend {
			continue
		}
		authForRegistration := item.Clone()
		opts := registrationOptsFor(isAuthModel)
		tasks = append(tasks, modelRegistrationTask{
			phase:    modelRegistrationPhase(authForRegistration),
			category: modelRegistrationCategory(authForRegistration),
			run: func(compatCache *openAICompatibilityRegistrationCache) {
				gen, errReg := s.completeModelRegistrationForAuthWithCacheOutcome(registrationCtx, authForRegistration, compatCache, opts)
				registeredGen.Store(authForRegistration.ID, gen)
				if errReg != nil {
					refreshedMu.Lock()
					authErrByID[authForRegistration.ID] = fmt.Errorf("auth %s: %w", authForRegistration.ID, errReg)
					refreshedMu.Unlock()
					return
				}
				latest, okLatest := s.coreManager.GetByID(authForRegistration.ID)
				if okLatest && latest != nil && !latest.Disabled && latest.Status != coreauth.StatusDisabled {
					refreshedMu.Lock()
					refreshedAuthIDs[latest.ID] = struct{}{}
					if isAuthModel {
						authModelClientIDs[latest.ID] = struct{}{}
					} else if isStaticAppend {
						staticAppendClients[latest.ID] = latest.Clone()
					}
					refreshedMu.Unlock()
				}
			},
		})
	}
	s.runModelRegistrationTasks(registrationCtx, tasks)
	if errCtx := registrationCtx.Err(); errCtx != nil {
		return PluginModelRefreshResult{}, errCtx
	}

	compatCache := s.newOpenAICompatibilityRegistrationCache()
	for _, latest := range s.coreManager.List() {
		isAuthModel, isCleanup, isStaticAppend := matchesPluginAuth(latest)
		if !isAuthModel && !isCleanup && !isStaticAppend {
			continue
		}
		lastGenVal, loaded := registeredGen.Load(latest.ID)
		lastGen, _ := lastGenVal.(uint64)
		if !loaded || latest.Generation != lastGen {
			s.ensureExecutorsForAuthWithContext(registrationCtx, latest, false)
			_, errReconcile := s.completeModelRegistrationForAuthWithCacheOutcome(registrationCtx, latest, compatCache, registrationOptsFor(isAuthModel))
			if errReconcile != nil {
				authErrByID[latest.ID] = fmt.Errorf("auth %s: %w", latest.ID, errReconcile)
				delete(refreshedAuthIDs, latest.ID)
				delete(authModelClientIDs, latest.ID)
				delete(staticAppendClients, latest.ID)
				continue
			}
			delete(authErrByID, latest.ID)
			if current, okCurrent := s.coreManager.GetByID(latest.ID); okCurrent && current != nil && !current.Disabled && current.Status != coreauth.StatusDisabled {
				refreshedAuthIDs[current.ID] = struct{}{}
				if isAuthModel {
					authModelClientIDs[current.ID] = struct{}{}
				} else if isStaticAppend {
					staticAppendClients[current.ID] = current.Clone()
				}
			}
		}
	}

	if errCtx := registrationCtx.Err(); errCtx != nil {
		return PluginModelRefreshResult{}, errCtx
	}
	if s.pluginHost.IsPluginFused(pluginID) {
		return PluginModelRefreshResult{}, ErrPluginFused
	}

	s.coreManager.RefreshSchedulerAll()

	uniqueModels := make(map[string]struct{})
	for _, clientID := range staticRes.StaticClientIDs {
		for _, model := range reg.GetModelsForClient(clientID) {
			if model != nil {
				if id := strings.TrimSpace(model.ID); id != "" {
					uniqueModels[id] = struct{}{}
				}
			}
		}
	}
	for authID := range authModelClientIDs {
		for _, model := range reg.GetModelsForClient(authID) {
			if model != nil {
				if id := strings.TrimSpace(model.ID); id != "" {
					uniqueModels[id] = struct{}{}
				}
			}
		}
	}
	for authID, authSnapshot := range staticAppendClients {
		if _, alreadyCounted := authModelClientIDs[authID]; alreadyCounted {
			continue
		}
		prefix := ""
		if authSnapshot != nil && strings.TrimSpace(authSnapshot.Prefix) != "" {
			prefix = strings.TrimSpace(authSnapshot.Prefix) + "/"
		}
		for _, model := range reg.GetModelsForClient(authID) {
			if model == nil {
				continue
			}
			id := strings.TrimSpace(model.ID)
			if id == "" {
				continue
			}
			rawID := id
			if prefix != "" && strings.HasPrefix(rawID, prefix) {
				rawID = strings.TrimPrefix(rawID, prefix)
			}
			if _, okStatic := staticRes.StaticAppendModelIDs[id]; okStatic {
				uniqueModels[id] = struct{}{}
				continue
			}
			if _, okRaw := staticRes.StaticAppendModelIDs[rawID]; okRaw {
				uniqueModels[id] = struct{}{}
			}
		}
	}

	res := PluginModelRefreshResult{
		PluginID:         pluginID,
		RefreshedAuths:   len(refreshedAuthIDs),
		RegisteredModels: len(uniqueModels),
	}
	if len(authErrByID) > 0 {
		errs := make([]error, 0, len(authErrByID))
		for _, errAuth := range authErrByID {
			errs = append(errs, errAuth)
		}
		return res, errors.Join(errs...)
	}
	s.clearPendingPluginModelCleanup(pluginID, pendingStaticProviders, pendingAuthCleanupProviders)
	return res, nil
}

func (s *Service) mergePendingPluginModelCleanup(pluginID string, staticProviders, authCleanupProviders map[string]struct{}) (map[string]struct{}, map[string]struct{}) {
	s.pluginModelRefreshMu.Lock()
	defer s.pluginModelRefreshMu.Unlock()

	if len(staticProviders) > 0 {
		if s.pluginPendingStaticSync == nil {
			s.pluginPendingStaticSync = make(map[string]map[string]struct{})
		}
		if s.pluginPendingStaticSync[pluginID] == nil {
			s.pluginPendingStaticSync[pluginID] = make(map[string]struct{}, len(staticProviders))
		}
		for provider := range staticProviders {
			if provider != "" {
				s.pluginPendingStaticSync[pluginID][provider] = struct{}{}
			}
		}
	}
	if len(authCleanupProviders) > 0 {
		if s.pluginPendingAuthCleanup == nil {
			s.pluginPendingAuthCleanup = make(map[string]map[string]struct{})
		}
		if s.pluginPendingAuthCleanup[pluginID] == nil {
			s.pluginPendingAuthCleanup[pluginID] = make(map[string]struct{}, len(authCleanupProviders))
		}
		for provider := range authCleanupProviders {
			if provider != "" {
				s.pluginPendingAuthCleanup[pluginID][provider] = struct{}{}
			}
		}
	}

	staticCopy := make(map[string]struct{}, len(s.pluginPendingStaticSync[pluginID]))
	for provider := range s.pluginPendingStaticSync[pluginID] {
		staticCopy[provider] = struct{}{}
	}
	authCleanupCopy := make(map[string]struct{}, len(s.pluginPendingAuthCleanup[pluginID]))
	for provider := range s.pluginPendingAuthCleanup[pluginID] {
		authCleanupCopy[provider] = struct{}{}
	}
	return staticCopy, authCleanupCopy
}

func (s *Service) clearPendingPluginModelCleanup(pluginID string, staticProviders, authCleanupProviders map[string]struct{}) {
	s.pluginModelRefreshMu.Lock()
	defer s.pluginModelRefreshMu.Unlock()

	if pending := s.pluginPendingStaticSync[pluginID]; len(pending) > 0 {
		for provider := range staticProviders {
			delete(pending, provider)
		}
		if len(pending) == 0 {
			delete(s.pluginPendingStaticSync, pluginID)
		}
	}
	if pending := s.pluginPendingAuthCleanup[pluginID]; len(pending) > 0 {
		for provider := range authCleanupProviders {
			delete(pending, provider)
		}
		if len(pending) == 0 {
			delete(s.pluginPendingAuthCleanup, pluginID)
		}
	}
}

func (s *Service) clearAllPendingPluginModelCleanup() {
	s.pluginModelRefreshMu.Lock()
	s.pluginPendingStaticSync = nil
	s.pluginPendingAuthCleanup = nil
	s.pluginModelRefreshMu.Unlock()
}

func resolvedAuthModelProviderKey(a *coreauth.Auth) string {
	if a == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(a.Provider))
}

func resolvedStaticAppendProviderKey(a *coreauth.Auth) string {
	if a == nil {
		return ""
	}
	provider := strings.ToLower(strings.TrimSpace(a.Provider))
	compatProviderKey, compatDisplayName, compatDetected := openAICompatInfoFromAuth(a)
	if !compatDetected && !strings.EqualFold(provider, "openai-compatibility") {
		return provider
	}
	providerKey := "openai-compatibility"
	compatName := strings.TrimSpace(a.Provider)
	if compatDetected {
		if compatProviderKey != "" {
			providerKey = compatProviderKey
		}
		if compatDisplayName != "" {
			compatName = compatDisplayName
		}
	}
	if a.Attributes != nil {
		if v := strings.TrimSpace(a.Attributes["compat_name"]); v != "" {
			compatName = v
		}
		if v := strings.TrimSpace(a.Attributes["provider_key"]); v != "" {
			providerKey = strings.ToLower(v)
		}
	}
	if providerKey == "openai-compatibility" && compatName != "" {
		providerKey = strings.ToLower(compatName)
	}
	if providerKey == "" {
		providerKey = "openai-compatibility"
	}
	return strings.ToLower(strings.TrimSpace(providerKey))
}

func pluginInstanceEnabledForService(item config.PluginInstanceConfig) bool {
	if item.Enabled == nil {
		return false
	}
	return *item.Enabled
}

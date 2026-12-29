package cliproxy

import (
	"context"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// antigravityModelRefreshRequest captures publication ownership at admission.
// A queued successor must not adopt a later epoch from an external publisher.
type antigravityModelRefreshRequest struct {
	onDemand      bool
	ctx           context.Context
	auth          *coreauth.Auth
	provider      string
	registryEpoch uint64
}

type antigravityHintPersistRequest struct {
	ctx      context.Context
	auth     *coreauth.Auth
	routeKey string
	endpoint string
	hints    antigravityModelCapabilityHints
	cancel   context.CancelFunc
}

// ensureLazyAntigravityCatalog performs ordinary fenced catalog discovery on actual model demand.
// Only a verified upstream catalog may publish a route, including dynamically assigned model names.
func (s *Service) ensureLazyAntigravityCatalog(ctx context.Context, model string) {
	if s == nil || s.coreManager == nil || ctx == nil || ctx.Err() != nil || pluginHostHasAuthModelProvider(s.pluginHost, "antigravity") {
		return
	}
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	if cfg == nil || cfg.Home.Enabled || cfg.Antigravity.RefreshMode != "lazy" {
		return
	}
	targetModel := lazyCatalogTargetModel(model)
	if targetModel == "" {
		return
	}
	now := antigravityNowFunc()
	reg := registry.GetGlobalRegistry()
	auths := s.coreManager.List()

	// Pass 1 (warm valid-token fast path): if any eligible, non-excluded credential
	// already has a valid access token and a fresh published catalog satisfying demand,
	// retry any pending post-registry persistence and return without re-running model
	// replacement or waking unprobed cold accounts.
	for _, a := range auths {
		if ctx.Err() != nil {
			return
		}
		if !s.isLazyAntigravityCatalogAuthEligible(ctx, a, targetModel, now) || !a.HasValidAccessToken(now) {
			continue
		}
		if _, ok := s.lazyCatalogSatisfyingModel(a, targetModel, reg, now); !ok {
			continue
		}
		state := s.lazyAntigravityCatalogCacheState(a, reg, now)
		if state.published {
			s.retryLazyAntigravityCatalogPersistence(ctx, a, state)
			return
		}
	}

	// Pass 2 (warm expired-token fast path): before waking any cold unprobed account,
	// refresh eligible credentials that already have a fresh published catalog satisfying
	// demand and only need an access-token refresh.
	var pass2Handled map[string]struct{}
	for _, a := range auths {
		if ctx.Err() != nil {
			return
		}
		if !s.isLazyAntigravityCatalogAuthEligible(ctx, a, targetModel, now) || a.HasValidAccessToken(now) {
			continue
		}
		if _, ok := s.lazyCatalogSatisfyingModel(a, targetModel, reg, now); !ok {
			continue
		}
		state := s.lazyAntigravityCatalogCacheState(a, reg, now)
		if !state.published {
			continue
		}
		if pass2Handled == nil {
			pass2Handled = make(map[string]struct{})
		}
		pass2Handled[a.ID] = struct{}{}
		updated, errRefresh := s.coreManager.RefreshExpiredAntigravityForDiscovery(ctx, a)
		if errRefresh != nil || updated == nil {
			continue
		}
		a = updated
		if !s.isLazyAntigravityCatalogAuthEligible(ctx, a, targetModel, now) || shouldSkipAntigravityModelProbe(a, now) {
			continue
		}
		latest, exists := s.coreManager.GetByID(a.ID)
		if !exists || latest == nil {
			continue
		}
		checkNow := antigravityNowFunc()
		if !latest.HasValidAccessToken(checkNow) || !s.isLazyAntigravityCatalogAuthEligible(ctx, latest, targetModel, checkNow) {
			continue
		}
		if _, ok := s.lazyCatalogSatisfyingModel(latest, targetModel, reg, checkNow); ok {
			latestState := s.lazyAntigravityCatalogCacheState(latest, reg, checkNow)
			if latestState.published {
				s.retryLazyAntigravityCatalogPersistence(ctx, latest, latestState)
				return
			}
		}
		// Cache became stale or invalidated during token refresh; re-probe this credential.
		s.executeAntigravityModelRefresh(&antigravityModelRefreshRequest{onDemand: true, ctx: ctx, auth: latest, provider: "antigravity", registryEpoch: reg.ClientRegistrationEpoch(latest.ID)})
		postLatest, postExists := s.coreManager.GetByID(latest.ID)
		if !postExists || postLatest == nil {
			continue
		}
		postNow := antigravityNowFunc()
		if postLatest.HasValidAccessToken(postNow) && s.isLazyAntigravityCatalogAuthEligible(ctx, postLatest, targetModel, postNow) {
			if _, ok := s.lazyCatalogSatisfyingModel(postLatest, targetModel, reg, postNow); ok {
				return
			}
		}
	}

	// Pass 3 (cold or stale discovery): refresh and probe unprobed/expired credentials
	// until one eligible credential publishes a catalog satisfying demand.
	for _, a := range auths {
		if ctx.Err() != nil {
			return
		}
		if a != nil && pass2Handled != nil {
			if _, handled := pass2Handled[a.ID]; handled {
				continue
			}
		}
		if !s.isLazyAntigravityCatalogAuthEligible(ctx, a, targetModel, now) {
			continue
		}
		_, supported := s.lazyCatalogSatisfyingModel(a, targetModel, reg, now)
		state := s.lazyAntigravityCatalogCacheState(a, reg, now)
		if !supported && state.published {
			// A current published catalog is authoritative even for a negative lookup. On cold
			// start, an unrecognized name can still be supplied by the upstream dynamic catalog.
			s.retryLazyAntigravityCatalogPersistence(ctx, a, state)
			continue
		}
		if !a.HasValidAccessToken(now) {
			updated, errRefresh := s.coreManager.RefreshExpiredAntigravityForDiscovery(ctx, a)
			if errRefresh != nil || updated == nil {
				continue
			}
			a = updated
			if !s.isLazyAntigravityCatalogAuthEligible(ctx, a, targetModel, now) {
				continue
			}
		}
		if shouldSkipAntigravityModelProbe(a, now) {
			continue
		}
		if supported && state.published {
			latest, exists := s.coreManager.GetByID(a.ID)
			if !exists || latest == nil {
				continue
			}
			checkNow := antigravityNowFunc()
			if !latest.HasValidAccessToken(checkNow) || !s.isLazyAntigravityCatalogAuthEligible(ctx, latest, targetModel, checkNow) {
				continue
			}
			if _, ok := s.lazyCatalogSatisfyingModel(latest, targetModel, reg, checkNow); ok {
				latestState := s.lazyAntigravityCatalogCacheState(latest, reg, checkNow)
				if latestState.published {
					s.retryLazyAntigravityCatalogPersistence(ctx, latest, latestState)
					return
				}
			}
			a = latest
		}
		s.executeAntigravityModelRefresh(&antigravityModelRefreshRequest{onDemand: true, ctx: ctx, auth: a, provider: "antigravity", registryEpoch: reg.ClientRegistrationEpoch(a.ID)})
		latest, exists := s.coreManager.GetByID(a.ID)
		if !exists || latest == nil {
			continue
		}
		checkNow := antigravityNowFunc()
		if !latest.HasValidAccessToken(checkNow) || !s.isLazyAntigravityCatalogAuthEligible(ctx, latest, targetModel, checkNow) {
			continue
		}
		if _, ok := s.lazyCatalogSatisfyingModel(latest, targetModel, reg, checkNow); ok {
			return
		}
	}
}

type lazyAntigravityCatalogCacheStatus struct {
	published        bool
	key              string
	revision         uint64
	needsEnumPublish bool
	needsHintPersist bool
	hintsForPersist  antigravityModelCapabilityHints
}

// lazyCatalogTargetModel mirrors RegisteredModelProviders so exact suffixed routes
// (such as an explicitly registered "auto(high)" without bare "auto") remain literal
// instead of collapsing to the virtual "auto" fallback.
func lazyCatalogTargetModel(requestedModel string) string {
	requestedModel = strings.TrimSpace(requestedModel)
	if requestedModel == "" {
		return ""
	}
	baseModel := strings.TrimSpace(thinking.ParseSuffix(requestedModel).ModelName)
	if baseModel == "" {
		return ""
	}
	if baseModel != requestedModel && len(util.GetProviderName(baseModel)) == 0 && len(util.GetProviderName(requestedModel)) > 0 {
		return requestedModel
	}
	return baseModel
}

func lazyCatalogAvailabilityModel(model string) string {
	if model == "auto" && len(util.GetProviderName("auto")) == 0 {
		return ""
	}
	return model
}

func (s *Service) isLazyAntigravityCatalogAuthEligible(ctx context.Context, a *coreauth.Auth, model string, now time.Time) bool {
	if a == nil || !strings.EqualFold(a.Provider, "antigravity") || isAntigravityAuthDisabled(a) || a.RequiresSignIn ||
		coreauth.HasUnauthorizedAuthFailure(a) || coreauth.HasAntigravityTOSViolation(a) ||
		isAntigravityTokenTerminallySuppressed(a) || coreauth.IsLazyAntigravityCatalogAuthExcluded(ctx, a.ID) {
		return false
	}
	return s.coreManager.IsAuthAvailableForLazyCatalogDiscovery(a, lazyCatalogAvailabilityModel(model), now)
}

func (s *Service) lazyAntigravityCatalogCacheState(a *coreauth.Auth, reg *registry.ModelRegistry, now time.Time) lazyAntigravityCatalogCacheStatus {
	if s == nil || a == nil || reg == nil {
		return lazyAntigravityCatalogCacheStatus{}
	}
	s.cfgMu.RLock()
	cfg := s.cfg
	s.cfgMu.RUnlock()
	aicodeMode := resolveAntigravityAICodeModeWithConfig(cfg)
	key := antigravityCapabilityKeyWithConfig(a, cfg)
	routeFP := antigravitySnapshotRouteFingerprint(a, aicodeMode)
	epoch := reg.ClientRegistrationEpoch(a.ID)
	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[key]
	published := entry.hints.ModelIDs != nil &&
		entry.appliedEpoch == epoch &&
		entry.appliedRevision == entry.hints.revision &&
		now.Before(entry.expiresAt) &&
		!entry.checkSeededEnums &&
		!s.antigravitySeededSnapshotStaleLocked(a, entry, routeFP) &&
		!(coreauth.AntigravityCatalogScopeDenied(a, aicodeMode) && !entry.hints.strictAICodeDenial)
	state := lazyAntigravityCatalogCacheStatus{
		published: published,
		key:       key,
		revision:  entry.hints.revision,
	}
	if published {
		state.needsEnumPublish = s.antigravitySnapshotNeedsPublishLocked(a, key, entry, routeFP)
		if s.coreManager != nil && entry.hints.canPersistCatalog() && entry.hints.revision != 0 && entry.persistedRevision < entry.hints.revision {
			state.needsHintPersist = true
			state.hintsForPersist = entry.hints.clone()
		}
	}
	antigravityCapabilityMu.RUnlock()
	return state
}

func (s *Service) retryLazyAntigravityCatalogPersistence(ctx context.Context, a *coreauth.Auth, state lazyAntigravityCatalogCacheStatus) {
	if s == nil || a == nil || ctx == nil || ctx.Err() != nil || (!state.needsEnumPublish && !state.needsHintPersist) {
		return
	}
	if state.needsEnumPublish && state.key != "" && state.revision != 0 {
		pubCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		s.cfgMu.RLock()
		lifetime := s.antigravityContext
		s.cfgMu.RUnlock()
		if lifetime != nil {
			stop := context.AfterFunc(lifetime, cancel)
			defer stop()
			if lifetime.Err() != nil {
				return
			}
		}
		s.publishAntigravityModelEnums(pubCtx, a, state.key, state.revision)
	}
	if state.needsHintPersist && state.key != "" && state.hintsForPersist.canPersistCatalog() {
		s.queueAntigravityHintPersistence(ctx, a, state.key, effectiveAntigravityV1InternalEndpoint(a), state.hintsForPersist)
	}
}

func (s *Service) lazyCatalogSatisfyingModel(a *coreauth.Auth, model string, reg *registry.ModelRegistry, now time.Time) (string, bool) {
	if s == nil || s.coreManager == nil || a == nil || reg == nil || model == "" {
		return "", false
	}
	if model != "auto" {
		if !reg.ClientSupportsModel(a.ID, model) {
			return "", false
		}
		if !s.coreManager.IsAuthAvailableForLazyCatalogDiscovery(a, model, now) {
			return "", false
		}
		return model, true
	}
	if reg.ClientSupportsModel(a.ID, "auto") && s.coreManager.IsAuthAvailableForLazyCatalogDiscovery(a, "auto", now) {
		return "auto", true
	}
	// Preserve explicitly registered "auto" routes rather than accepting arbitrary
	// concrete models when a provider registered literal "auto".
	if len(util.GetProviderName("auto")) > 0 {
		return "", false
	}
	for _, info := range reg.GetModelsForClient(a.ID) {
		if info == nil {
			continue
		}
		candidate := strings.TrimSpace(info.ID)
		if candidate == "" {
			continue
		}
		if s.coreManager.IsAuthAvailableForLazyCatalogDiscovery(a, candidate, now) {
			return candidate, true
		}
	}
	return "", false
}

// queueAntigravityModelRefresh coalesces registration and periodic probes into
// one worker per account. Repeated updates replace a single queued successor,
// rather than accumulating singleflight followers while an upstream is stalled.
func (s *Service) queueAntigravityModelRefresh(ctx context.Context, auth *coreauth.Auth, provider string) {
	if s == nil || auth == nil || auth.ID == "" || shouldSkipAntigravityModelProbe(auth, antigravityNowFunc()) || s.antigravityHomeEnabled() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || pluginHostHasAuthModelProvider(s.pluginHost, auth.Provider) {
		return
	}
	s.cfgMu.RLock()
	if s.cfg != nil && s.cfg.Antigravity.RefreshMode == "lazy" {
		s.cfgMu.RUnlock()
		return
	}
	lifetime := s.antigravityContext
	s.cfgMu.RUnlock()
	if lifetime != nil && lifetime.Err() != nil {
		return
	}
	request := &antigravityModelRefreshRequest{
		ctx: ctx, auth: auth.Clone(), provider: provider,
		registryEpoch: GlobalModelRegistry().ClientRegistrationEpoch(auth.ID),
	}
	token, _ := request.auth.Metadata["access_token"].(string)
	probe := &antigravityAccountProbe{
		auth: request.auth, routeKey: s.antigravityCapabilityKey(request.auth), token: strings.TrimSpace(token),
	}
	s.antigravityProbeMu.Lock()
	// Late stale callers must not replace the latest queued auth snapshot.
	if ctx.Err() != nil || !s.antigravityAccountProbeCurrent(probe) {
		s.antigravityProbeMu.Unlock()
		return
	}
	if s.antigravityRefreshPending == nil {
		s.antigravityRefreshPending = make(map[string]*antigravityModelRefreshRequest)
	}
	queued, running := s.antigravityRefreshPending[auth.ID]
	if queued != nil && queued.registryEpoch > request.registryEpoch {
		// Concurrent registration callers can reach admission out of order.
		s.antigravityProbeMu.Unlock()
		return
	}
	s.antigravityRefreshPending[auth.ID] = request
	if !running {
		s.antigravityProbeWg.Add(1)
	}
	s.antigravityProbeMu.Unlock()
	if !running {
		go s.runAntigravityAccountRefresh(auth.ID)
	}
}

func (s *Service) runAntigravityAccountRefresh(authID string) {
	defer s.antigravityProbeWg.Done()
	defer s.signalAntigravityModelRefresh()
	for {
		s.antigravityProbeMu.Lock()
		request := s.antigravityRefreshPending[authID]
		if request == nil {
			delete(s.antigravityRefreshPending, authID)
			s.antigravityProbeMu.Unlock()
			return
		}
		s.antigravityRefreshPending[authID] = nil
		s.antigravityProbeMu.Unlock()
		s.executeAntigravityModelRefresh(request)
	}
}

func (s *Service) executeAntigravityModelRefresh(request *antigravityModelRefreshRequest) {
	if request.ctx.Err() != nil || pluginHostHasAuthModelProvider(s.pluginHost, request.auth.Provider) {
		return
	}
	probeCtx, cancel := context.WithCancel(request.ctx)
	defer cancel()
	s.cfgMu.RLock()
	if !request.onDemand && s.cfg != nil && s.cfg.Antigravity.RefreshMode == "lazy" {
		s.cfgMu.RUnlock()
		return
	}
	lifetime := s.antigravityContext
	s.cfgMu.RUnlock()
	if lifetime != nil {
		stop := context.AfterFunc(lifetime, cancel)
		defer stop()
		if lifetime.Err() != nil {
			return
		}
	}
	s.checkSeededAntigravityModelEnums(probeCtx, request.auth)
	expectedKey, hints := s.probeAndRegisterAntigravityModels(probeCtx, request.auth, request.provider, request.auth.RegistrationEpoch, request.registryEpoch)
	if hints.ModelIDs != nil {
		s.publishAntigravityModelEnums(probeCtx, request.auth, expectedKey, hints.revision)
	}
	if hints.canPersistCatalog() {
		s.queueAntigravityHintPersistence(request.ctx, request.auth, expectedKey, effectiveAntigravityV1InternalEndpoint(request.auth), hints)
	}
}

// antigravityAccountProbe owns both queued and connected work for one auth snapshot.
// Cancellation releases network slots without imposing an upstream timeout.
type antigravityAccountProbe struct {
	auth      *coreauth.Auth
	routeKey  string
	flightKey string
	token     string
	cancel    context.CancelFunc
}

func (s *Service) beginAntigravityAccountProbe(parent context.Context, auth *coreauth.Auth, routeKey, flightKey, token string) (context.Context, func(), bool) {
	ctx, cancel := context.WithCancel(parent)
	s.cfgMu.RLock()
	lifetime := s.antigravityContext
	s.cfgMu.RUnlock()
	var stop func() bool
	if lifetime != nil {
		stop = context.AfterFunc(lifetime, cancel)
		if lifetime.Err() != nil {
			cancel()
		}
	}
	var changes <-chan struct{}
	var unsubscribe func()
	if s.coreManager != nil {
		// Subscribe before validation, so a native refresh/removal cannot fall
		// between checking the auth and installing the invalidation observer.
		changes, unsubscribe = s.coreManager.WatchAuthChanges(auth.ID)
	}
	var watcherDone chan struct{}
	probe := &antigravityAccountProbe{auth: auth.Clone(), routeKey: routeKey, flightKey: flightKey, token: token, cancel: cancel}
	s.antigravityProbeMu.Lock()
	valid := ctx.Err() == nil && s.antigravityAccountProbeCurrent(probe)
	if valid {
		if s.antigravityAccountProbes == nil {
			s.antigravityAccountProbes = make(map[string]map[*antigravityAccountProbe]struct{})
		}
		if s.antigravityAccountProbes[auth.ID] == nil {
			s.antigravityAccountProbes[auth.ID] = make(map[*antigravityAccountProbe]struct{})
		}
		s.antigravityAccountProbes[auth.ID][probe] = struct{}{}
	}
	s.antigravityProbeMu.Unlock()
	if valid && changes != nil {
		watcherDone = make(chan struct{})
		go func() {
			defer close(watcherDone)
			for {
				select {
				case <-ctx.Done():
					return
				case _, open := <-changes:
					if !open {
						return
					}
					s.cancelStaleAntigravityProbes(auth.ID)
				}
			}
		}()
	}
	cleanup := func() {
		cancel()
		if unsubscribe != nil {
			unsubscribe()
		}
		if watcherDone != nil {
			<-watcherDone
		}
		if stop != nil {
			stop()
		}
		s.antigravityProbeMu.Lock()
		delete(s.antigravityAccountProbes[auth.ID], probe)
		if len(s.antigravityAccountProbes[auth.ID]) == 0 {
			delete(s.antigravityAccountProbes, auth.ID)
		}
		s.antigravityProbeMu.Unlock()
		s.signalAntigravityModelRefresh()
	}
	if !valid {
		cleanup()
		return ctx, func() {}, false
	}
	return ctx, cleanup, true
}

// Caller holds antigravityProbeMu, making tracking and invalidation indivisible.
func (s *Service) antigravityAccountProbeCurrent(probe *antigravityAccountProbe) bool {
	if s.antigravityHomeEnabled() {
		return false
	}
	current := probe.auth
	if s.coreManager != nil {
		var exists bool
		current, exists = s.coreManager.GetByID(probe.auth.ID)
		if !exists || current == nil {
			return false
		}
	}
	token, _ := current.Metadata["access_token"].(string)
	return !shouldSkipAntigravityModelProbe(current, antigravityNowFunc()) &&
		antigravityAuthModelSettingsEqual(current, probe.auth) &&
		s.antigravityCapabilityKey(current) == probe.routeKey && strings.TrimSpace(token) == probe.token
}

// Run after the manager/config mutation. New probes check current state while
// joining this same map, so deletion cannot slip between validation and tracking.
// Empty authID invalidates stale probes across all accounts after config changes.
func (s *Service) queueAntigravityHintPersistence(ctx context.Context, auth *coreauth.Auth, expectedKey, endpoint string, hints antigravityModelCapabilityHints) {
	if s == nil || s.coreManager == nil || auth == nil || auth.ID == "" || isAntigravityAuthDisabled(auth) || expectedKey == "" || !hints.canPersistCatalog() || hints.revision == 0 || s.antigravityHomeEnabled() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil || pluginHostHasAuthModelProvider(s.pluginHost, auth.Provider) {
		return
	}
	s.cfgMu.RLock()
	lifetime := s.antigravityContext
	s.cfgMu.RUnlock()
	if lifetime != nil && lifetime.Err() != nil {
		return
	}
	antigravityCapabilityMu.RLock()
	entry := antigravityCapabilityCache[expectedKey]
	stale := !entry.hints.canPersistCatalog() || entry.hints.revision != hints.revision || entry.persistedRevision >= hints.revision
	antigravityCapabilityMu.RUnlock()
	if stale {
		return
	}
	request := &antigravityHintPersistRequest{
		ctx:      ctx,
		auth:     auth.Clone(),
		routeKey: expectedKey,
		endpoint: endpoint,
		hints:    hints.clone(),
	}
	s.antigravityProbeMu.Lock()
	if ctx.Err() != nil || !s.antigravityHintPersistCurrent(request) {
		s.antigravityProbeMu.Unlock()
		return
	}
	if s.antigravityPersistPending == nil {
		s.antigravityPersistPending = make(map[string]*antigravityHintPersistRequest)
	}
	queued, running := s.antigravityPersistPending[auth.ID]
	if queued != nil && queued.hints.revision > request.hints.revision {
		s.antigravityProbeMu.Unlock()
		return
	}
	if active := s.antigravityPersistActive[auth.ID]; active != nil && (active.hints.revision < request.hints.revision || active.routeKey != request.routeKey) {
		if active.cancel != nil {
			active.cancel()
		}
	}
	s.antigravityPersistPending[auth.ID] = request
	if !running {
		s.antigravityProbeWg.Add(1)
	}
	s.antigravityProbeMu.Unlock()
	if !running {
		go s.runAntigravityHintPersistence(auth.ID)
	}
}

func (s *Service) runAntigravityHintPersistence(authID string) {
	defer s.antigravityProbeWg.Done()
	defer s.signalAntigravityModelRefresh()
	for {
		s.antigravityProbeMu.Lock()
		request := s.antigravityPersistPending[authID]
		if request == nil {
			delete(s.antigravityPersistPending, authID)
			delete(s.antigravityPersistActive, authID)
			s.antigravityProbeMu.Unlock()
			return
		}
		s.antigravityPersistPending[authID] = nil
		persistCtx, cancel := context.WithCancel(request.ctx)
		request.cancel = cancel
		if s.antigravityPersistActive == nil {
			s.antigravityPersistActive = make(map[string]*antigravityHintPersistRequest)
		}
		s.antigravityPersistActive[authID] = request
		s.antigravityProbeMu.Unlock()
		s.executeAntigravityHintPersistence(persistCtx, cancel, request)
	}
}

func (s *Service) executeAntigravityHintPersistence(persistCtx context.Context, cancel context.CancelFunc, request *antigravityHintPersistRequest) {
	defer cancel()
	if persistCtx.Err() != nil || pluginHostHasAuthModelProvider(s.pluginHost, request.auth.Provider) {
		return
	}
	s.cfgMu.RLock()
	lifetime := s.antigravityContext
	s.cfgMu.RUnlock()
	if lifetime != nil {
		stop := context.AfterFunc(lifetime, cancel)
		defer stop()
		if lifetime.Err() != nil {
			return
		}
	}
	if s.persistAntigravityCapabilityHints(persistCtx, request.auth, request.routeKey, request.endpoint, request.hints) && request.ctx.Err() == nil {
		s.queueAntigravityHintPersistence(request.ctx, request.auth, request.routeKey, request.endpoint, request.hints)
	}
}

func (s *Service) antigravityHintPersistCurrent(request *antigravityHintPersistRequest) bool {
	if request == nil || request.auth == nil || s.antigravityHomeEnabled() {
		return false
	}
	current := request.auth
	if s.coreManager != nil {
		var exists bool
		current, exists = s.coreManager.GetByID(request.auth.ID)
		if !exists || current == nil {
			return false
		}
	}
	return !current.Disabled && current.Status != coreauth.StatusDisabled &&
		current.Provider == request.auth.Provider &&
		current.RegistrationEpoch == request.auth.RegistrationEpoch &&
		s.antigravityCapabilityKey(current) == request.routeKey
}

func (s *Service) cancelStaleAntigravityProbes(authID string) {
	if s == nil {
		return
	}
	s.antigravityProbeMu.Lock()
	for id, probes := range s.antigravityAccountProbes {
		if authID != "" && id != authID {
			continue
		}
		for probe := range probes {
			if !s.antigravityAccountProbeCurrent(probe) {
				probe.cancel()
				// An updated snapshot with the same token may start immediately instead
				// of joining an obsolete leader that is still unwinding its HTTP request.
				antigravityCapabilityGroup.Forget(probe.flightKey)
				delete(probes, probe)
			}
		}
		if len(probes) == 0 {
			delete(s.antigravityAccountProbes, id)
		}
	}
	for id, active := range s.antigravityPersistActive {
		if authID != "" && id != authID {
			continue
		}
		if active != nil && !s.antigravityHintPersistCurrent(active) {
			if active.cancel != nil {
				active.cancel()
			}
		}
	}
	for id, pending := range s.antigravityPersistPending {
		if authID != "" && id != authID {
			continue
		}
		if pending != nil && !s.antigravityHintPersistCurrent(pending) {
			s.antigravityPersistPending[id] = nil
		}
	}
	s.antigravityProbeMu.Unlock()
	s.signalAntigravityModelRefresh()
}

func (s *Service) antigravityModelRefreshWake() chan struct{} {
	s.antigravityProbeMu.Lock()
	defer s.antigravityProbeMu.Unlock()
	if s.antigravityRefreshWake == nil {
		s.antigravityRefreshWake = make(chan struct{}, 1)
	}
	return s.antigravityRefreshWake
}

func (s *Service) signalAntigravityModelRefresh() {
	if s == nil {
		return
	}
	select {
	case s.antigravityModelRefreshWake() <- struct{}{}:
	default:
	}
}

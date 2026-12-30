package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	modelmetadata "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/modelcatalog/metadata"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

var (
	// ErrInvalidPluginID reports a malformed plugin identifier.
	ErrInvalidPluginID = errors.New("invalid plugin id")
	// ErrPluginNotFound reports a plugin that does not exist or is disabled.
	ErrPluginNotFound = errors.New("plugin not found or disabled")
	// ErrPluginFused reports a plugin that is currently fused after a panic.
	ErrPluginFused = errors.New("plugin is fused")
)

// PluginModelRefreshResult summarizes one plugin model registration refresh.
type PluginModelRefreshResult struct {
	PluginID         string `json:"plugin_id"`
	RefreshedAuths   int    `json:"refreshed_auths"`
	RegisteredModels int    `json:"registered_models"`
}

// PluginStaticModelRefresh describes the updated static registration state and
// affected provider sets for a single plugin after refreshing its static models.
type PluginStaticModelRefresh struct {
	PluginID                   string
	HasModelProvider           bool
	AuthModelProviders         map[string]struct{}
	PreviousAuthModelProviders map[string]struct{}
	StaticAppendProviders      map[string]struct{}
	StaticClientIDs            []string
	StaticAppendModelIDs       map[string]struct{}
}

// PluginStatus reports whether plugin id is registered in the active snapshot
// and whether it is currently fused.
func (h *Host) PluginStatus(id string) (registered bool, fused bool) {
	if h == nil {
		return false, false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	fused = h.isPluginFusedLocked(id)
	for _, record := range h.activeRecordsFromSnapshotLocked(h.Snapshot()) {
		if record.id == id {
			registered = true
			break
		}
	}
	return registered, fused
}

// IsPluginFused reports whether plugin id is currently fused.
func (h *Host) IsPluginFused(id string) bool {
	return h.isPluginFused(strings.TrimSpace(id))
}

// EnabledPluginIDs returns the sorted IDs of active, non-fused plugins in the
// current runtime snapshot.
func (h *Host) EnabledPluginIDs() []string {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	records := h.activeRecordsFromSnapshotLocked(h.Snapshot())
	if len(records) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(records))
	ids := make([]string, 0, len(records))
	for _, record := range records {
		if record.id == "" || h.isPluginFusedLocked(record.id) {
			continue
		}
		if _, exists := seen[record.id]; exists {
			continue
		}
		seen[record.id] = struct{}{}
		ids = append(ids, record.id)
	}
	sort.Strings(ids)
	return ids
}

// AuthModelProviderOwner returns the ID of the active plugin that currently
// handles ModelsForAuth for provider, or "" if no active plugin handles it.
func (h *Host) AuthModelProviderOwner(provider string) string {
	if h == nil {
		return ""
	}
	providerKey := normalizeProviderID(provider)
	if providerKey == "" {
		return ""
	}
	for _, record := range h.activeRecords() {
		if h.authModelProviderMatches(record, providerKey) {
			return record.id
		}
	}
	return ""
}

// AuthModelProviderOwnedBy reports whether pluginID is the active owner for
// ModelsForAuth on provider. It avoids querying lower-priority plugins when
// pluginID itself is matched first.
func (h *Host) AuthModelProviderOwnedBy(pluginID, provider string) bool {
	if h == nil {
		return false
	}
	pluginID = strings.TrimSpace(pluginID)
	providerKey := normalizeProviderID(provider)
	if pluginID == "" || providerKey == "" {
		return false
	}
	for _, record := range h.activeRecords() {
		if h.authModelProviderMatches(record, providerKey) {
			return record.id == pluginID
		}
		if record.id == pluginID {
			return false
		}
	}
	return false
}

func (h *Host) collectPluginStaticModelRegistrations(ctx context.Context, record capabilityRecord) ([]pluginModelRegistration, []string, error) {
	modelProvider := record.plugin.Capabilities.ModelProvider
	registrar := record.plugin.Capabilities.ModelRegistrar
	if modelProvider == nil && registrar == nil {
		return nil, nil, nil
	}
	var resp pluginapi.ModelRegistrationResponse
	var errRegisterModels error
	if modelProvider != nil {
		modelResp, errStaticModels := h.callModelProviderStaticModels(ctx, record, modelProvider)
		errRegisterModels = errStaticModels
		resp = pluginapi.ModelRegistrationResponse{
			Provider:      modelResp.Provider,
			Models:        modelResp.Models,
			Registrations: modelResp.Registrations,
		}
	} else {
		resp, errRegisterModels = h.callModelRegistrar(ctx, record, registrar)
	}
	if errRegisterModels != nil {
		return nil, nil, errRegisterModels
	}

	entries := normalizeModelRegistrationResponse(resp)
	var providersForPlugin []string
	seenProviders := make(map[string]struct{}, len(entries))
	var regsForPlugin []pluginModelRegistration
	regIndexByProvider := make(map[string]int, len(entries))
	for _, entry := range entries {
		provider := strings.ToLower(strings.TrimSpace(entry.Provider))
		if provider == "" || len(entry.Models) == 0 {
			continue
		}

		models := make([]*registry.ModelInfo, 0, len(entry.Models))
		for _, item := range entry.Models {
			model := modelmetadata.FromPluginModel(item)
			if model == nil || strings.TrimSpace(model.ID) == "" {
				continue
			}
			model.ID = strings.TrimSpace(model.ID)
			models = append(models, model)
		}
		if len(models) == 0 {
			continue
		}

		if _, exists := seenProviders[provider]; !exists {
			seenProviders[provider] = struct{}{}
			providersForPlugin = append(providersForPlugin, provider)
		}
		if idx, exists := regIndexByProvider[provider]; exists {
			merged := map[string][]*registry.ModelInfo{provider: regsForPlugin[idx].models}
			appendModelsForProvider(merged, provider, models)
			regsForPlugin[idx].models = merged[provider]
			continue
		}
		regIndexByProvider[provider] = len(regsForPlugin)
		regsForPlugin = append(regsForPlugin, pluginModelRegistration{
			pluginID:           record.id,
			provider:           provider,
			priority:           record.priority,
			models:             cloneRegistryModels(models),
			hasExecutor:        record.plugin.Capabilities.Executor != nil,
			allowsStaticClient: record.plugin.Capabilities.Executor != nil && executorScopeAllowsStaticModels(record.plugin.Capabilities),
			hasModelProvider:   modelProvider != nil,
		})
	}
	return regsForPlugin, providersForPlugin, nil
}

// RefreshPluginStaticModels refreshes only the target plugin's static model
// registrations and static executor model clients without invoking other plugins
// or restarting any plugin process. When withExecutorLock is non-nil, executor
// ownership checks and manager/registry commit operations run serialized inside it.
func (h *Host) RefreshPluginStaticModels(
	ctx context.Context,
	pluginID string,
	manager executorManager,
	modelRegistry modelProviderRegistry,
	withExecutorLock func(func()),
) (PluginStaticModelRefresh, error) {
	pluginID = strings.TrimSpace(pluginID)
	if !ValidatePluginID(pluginID) {
		return PluginStaticModelRefresh{}, ErrInvalidPluginID
	}
	if h == nil {
		return PluginStaticModelRefresh{}, ErrPluginNotFound
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return PluginStaticModelRefresh{}, errCtx
	}

	h.mu.Lock()
	if h.isPluginFusedLocked(pluginID) {
		h.mu.Unlock()
		return PluginStaticModelRefresh{}, ErrPluginFused
	}
	snap := h.Snapshot()
	var (
		record capabilityRecord
		found  bool
	)
	for _, candidate := range h.activeRecordsFromSnapshotLocked(snap) {
		if candidate.id == pluginID {
			record = candidate
			found = true
			break
		}
	}
	if !found {
		h.mu.Unlock()
		return PluginStaticModelRefresh{}, ErrPluginNotFound
	}

	oldProviders := h.pluginRegisteredProvidersLocked(pluginID)
	oldStaticAppendProviders := h.pluginStaticAppendProvidersLocked(pluginID)
	h.mu.Unlock()

	caps := record.plugin.Capabilities
	regsForPlugin, providersForPlugin, errCollect := h.collectPluginStaticModelRegistrations(ctx, record)
	if h.isPluginFused(pluginID) {
		return PluginStaticModelRefresh{}, ErrPluginFused
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return PluginStaticModelRefresh{}, errCtx
	}
	if errCollect != nil {
		log.Warnf("pluginhost: model registrar %s refresh failed: %v", record.id, errCollect)
		return PluginStaticModelRefresh{}, fmt.Errorf("refresh static models for plugin %s: %w", pluginID, errCollect)
	}

	allowsStatic := caps.Executor != nil && executorScopeAllowsStaticModels(caps)
	var (
		execProvider   string
		okExecProvider bool
	)
	if caps.Executor != nil {
		if allowsStatic && len(providersForPlugin) > 0 {
			execProvider = providersForPlugin[0]
			okExecProvider = execProvider != ""
		}
		if !okExecProvider {
			identifier, okIdentifier := h.callExecutorIdentifier(record.id, caps.Executor)
			if h.isPluginFused(pluginID) {
				return PluginStaticModelRefresh{}, ErrPluginFused
			}
			if okIdentifier {
				execProvider = normalizeProviderID(identifier)
				okExecProvider = execProvider != ""
			}
		}
		if !okExecProvider && len(providersForPlugin) > 0 {
			execProvider = providersForPlugin[0]
			okExecProvider = execProvider != ""
		}
	}

	if errCtx := ctx.Err(); errCtx != nil {
		return PluginStaticModelRefresh{}, errCtx
	}

	// Collect OAuth executor providers for this plugin outside locks so we know which
	// providers must keep their executor even when static models are cleared.
	oauthExecutorProviders := make(map[string]struct{})
	if caps.Executor != nil && executorScopeAllowsOAuthModels(caps) {
		for _, authProvider := range h.recordOAuthExecutorProviders(record) {
			if authProvider != "" {
				oauthExecutorProviders[authProvider] = struct{}{}
			}
		}
		if h.isPluginFused(pluginID) {
			return PluginStaticModelRefresh{}, ErrPluginFused
		}
	}

	if errCtx := ctx.Err(); errCtx != nil {
		return PluginStaticModelRefresh{}, errCtx
	}

	var (
		commitErr           error
		activeStaticClients []string
		selectedStatic      []*registry.ModelInfo
		newStaticAppendIDs  = make(map[string]struct{})
		newStaticAppendProv = make(map[string]struct{})
	)
	runCommit := func() {
		if errCtx := ctx.Err(); errCtx != nil {
			commitErr = errCtx
			return
		}

		var (
			newExecutorAdapter     *executorRegistration
			newStaticClient        *modelClientRegistration
			staleStaticClients     []string
			staleExecutorProviders []string
		)

		h.mu.Lock()
		trackedExecutorProviders := make([]string, 0, len(h.executorProviders))
		for provider := range h.executorProviders {
			if provider != "" {
				trackedExecutorProviders = append(trackedExecutorProviders, provider)
			}
		}
		h.mu.Unlock()

		candidateStaleProviders := make(map[string]struct{}, len(oldProviders)+len(trackedExecutorProviders))
		for provider := range oldProviders {
			candidateStaleProviders[provider] = struct{}{}
		}
		for _, provider := range trackedExecutorProviders {
			candidateStaleProviders[provider] = struct{}{}
		}

		affectedProviders := make(map[string]struct{}, len(candidateStaleProviders)+len(providersForPlugin)+1)
		for provider := range candidateStaleProviders {
			affectedProviders[provider] = struct{}{}
		}
		for _, provider := range providersForPlugin {
			if provider != "" {
				affectedProviders[provider] = struct{}{}
			}
		}
		if execProvider != "" {
			affectedProviders[execProvider] = struct{}{}
		}

		nativeProviders := make(map[string]bool, len(affectedProviders))
		providerOwners := make(map[string]string, len(affectedProviders))
		if manager != nil {
			for provider := range affectedProviders {
				isNative, ownerID := h.executorOwner(manager, provider)
				nativeProviders[provider] = isNative
				if ownerID != "" {
					providerOwners[provider] = ownerID
				}
			}
		}

		if allowsStatic && okExecProvider && manager != nil {
			if !nativeProviders[execProvider] && !h.executorOwnedByHigherPriorityPlugin(record, providerOwners[execProvider]) {
				if len(regsForPlugin) > 0 {
					selectedStatic = h.selectStaticModelsForPlugin(record, execProvider, regsForPlugin[0].models, manager, modelRegistry, providerOwners)
					if len(selectedStatic) > 0 {
						adapterReg := newExecutorAdapterRegistration(h, record, execProvider, caps.Executor)
						newExecutorAdapter = &adapterReg
						clientID := pluginExecutorModelClientID(record.id, execProvider)
						newStaticClient = &modelClientRegistration{
							clientID: clientID,
							provider: execProvider,
							models:   cloneRegistryModels(selectedStatic),
						}
					}
				} else {
					// Match RegisterExecutors: a static-scoped executor with an empty
					// catalog still registers its executor adapter by Identifier().
					adapterReg := newExecutorAdapterRegistration(h, record, execProvider, caps.Executor)
					newExecutorAdapter = &adapterReg
				}
			}
		}

		// Determine stale executor providers previously owned by this plugin that it no longer serves.
		if allowsStatic && manager != nil {
			for oldProv := range candidateStaleProviders {
				if providerOwners[oldProv] != pluginID {
					continue
				}
				if newExecutorAdapter != nil && newExecutorAdapter.provider == oldProv {
					continue
				}
				if _, keepOAuth := oauthExecutorProviders[oldProv]; keepOAuth {
					continue
				}
				if executorScopeAllowsOAuthModels(caps) && okExecProvider && oldProv == execProvider {
					continue
				}
				staleExecutorProviders = append(staleExecutorProviders, oldProv)
			}
		}

		h.mu.Lock()
		if errCtx := ctx.Err(); errCtx != nil {
			h.mu.Unlock()
			commitErr = errCtx
			return
		}
		if h.isPluginFusedLocked(pluginID) {
			h.mu.Unlock()
			commitErr = ErrPluginFused
			return
		}
		if !h.recordCurrentLocked(record) {
			h.mu.Unlock()
			commitErr = ErrPluginNotFound
			return
		}

		if len(regsForPlugin) > 0 {
			if h.modelRegistrations == nil {
				h.modelRegistrations = make(map[string]pluginModelRegistration)
			}
			if h.pluginModelRegistrations == nil {
				h.pluginModelRegistrations = make(map[string][]pluginModelRegistration)
			}
			if h.modelProviders == nil {
				h.modelProviders = make(map[string]string)
			}
			if h.modelProviderSets == nil {
				h.modelProviderSets = make(map[string][]string)
			}
			h.modelRegistrations[pluginID] = regsForPlugin[0]
			h.pluginModelRegistrations[pluginID] = regsForPlugin
			h.modelProviders[pluginID] = providersForPlugin[0]
			h.modelProviderSets[pluginID] = providersForPlugin
		} else {
			delete(h.modelRegistrations, pluginID)
			delete(h.pluginModelRegistrations, pluginID)
			delete(h.modelProviders, pluginID)
			delete(h.modelProviderSets, pluginID)
		}

		if allowsStatic && manager != nil {
			if newStaticClient != nil {
				if h.executorStaticModels == nil {
					h.executorStaticModels = make(map[string]map[string][]*registryModelInfo)
				}
				h.executorStaticModels[pluginID] = map[string][]*registryModelInfo{
					newStaticClient.provider: cloneRegistryModels(newStaticClient.models),
				}
				if h.executorProviders == nil {
					h.executorProviders = make(map[string]struct{})
				}
				h.executorProviders[newStaticClient.provider] = struct{}{}
				if h.executorModelClientIDs == nil {
					h.executorModelClientIDs = make(map[string]struct{})
				}
				h.executorModelClientIDs[newStaticClient.clientID] = struct{}{}
				activeStaticClients = append(activeStaticClients, newStaticClient.clientID)
			} else {
				delete(h.executorStaticModels, pluginID)
				if newExecutorAdapter != nil {
					if h.executorProviders == nil {
						h.executorProviders = make(map[string]struct{})
					}
					h.executorProviders[newExecutorAdapter.provider] = struct{}{}
				}
			}

			for _, staleProv := range staleExecutorProviders {
				delete(h.executorProviders, staleProv)
			}

			clientPrefix := "plugin:" + pluginID + ":"
			for clientID := range h.executorModelClientIDs {
				if !strings.HasPrefix(clientID, clientPrefix) || !strings.HasSuffix(clientID, ":executor") {
					continue
				}
				if newStaticClient != nil && clientID == newStaticClient.clientID {
					continue
				}
				delete(h.executorModelClientIDs, clientID)
				staleStaticClients = append(staleStaticClients, clientID)
			}
		} else {
			clientPrefix := "plugin:" + pluginID + ":"
			for clientID := range h.executorModelClientIDs {
				if strings.HasPrefix(clientID, clientPrefix) && strings.HasSuffix(clientID, ":executor") {
					activeStaticClients = append(activeStaticClients, clientID)
				}
			}
		}

		h.rebuildAffectedProviderModelsLocked(affectedProviders, nativeProviders)
		newStaticAppendProv = h.pluginStaticAppendProvidersLocked(pluginID)
		for _, reg := range h.pluginRegistrationsLocked(pluginID) {
			if !reg.hasExecutor {
				for _, m := range reg.models {
					if m != nil && strings.TrimSpace(m.ID) != "" {
						newStaticAppendIDs[strings.TrimSpace(m.ID)] = struct{}{}
					}
				}
				continue
			}
			if reg.allowsStaticClient {
				var appended []*registryModelInfo
				if nativeProviders[reg.provider] {
					appended = reg.models
				} else {
					appended = h.executorStaticModels[pluginID][reg.provider]
				}
				for _, m := range appended {
					if m != nil && strings.TrimSpace(m.ID) != "" {
						newStaticAppendIDs[strings.TrimSpace(m.ID)] = struct{}{}
					}
				}
				continue
			}
			if !reg.hasModelProvider {
				for _, m := range reg.models {
					if m != nil && strings.TrimSpace(m.ID) != "" {
						newStaticAppendIDs[strings.TrimSpace(m.ID)] = struct{}{}
					}
				}
			}
		}
		h.mu.Unlock()

		if newExecutorAdapter != nil && manager != nil {
			isNative, ownerID := h.executorOwner(manager, newExecutorAdapter.provider)
			if !isNative && !h.executorOwnedByHigherPriorityPlugin(record, ownerID) {
				manager.RegisterExecutor(newExecutorAdapter.adapter)
			}
		}
		if manager != nil {
			sort.Strings(staleExecutorProviders)
			for _, staleProv := range staleExecutorProviders {
				isNative, ownerID := h.executorOwner(manager, staleProv)
				if !isNative && ownerID == pluginID {
					manager.UnregisterExecutor(staleProv)
				}
			}
		}
		if modelRegistry != nil {
			if newStaticClient != nil {
				modelRegistry.RegisterClient(newStaticClient.clientID, newStaticClient.provider, newStaticClient.models)
			}
			sort.Strings(staleStaticClients)
			for _, clientID := range staleStaticClients {
				modelRegistry.UnregisterClient(clientID)
			}
		}
		sort.Strings(activeStaticClients)
	}

	if withExecutorLock != nil {
		withExecutorLock(runCommit)
	} else {
		runCommit()
	}
	if commitErr != nil {
		return PluginStaticModelRefresh{}, commitErr
	}

	authModelProviders := make(map[string]struct{})
	if caps.ModelProvider != nil && executorScopeAllowsOAuthModels(caps) {
		for _, provider := range h.pluginAuthModelCandidateProviders(record, providersForPlugin, execProvider) {
			if h.authModelProviderMatches(record, provider) {
				authModelProviders[provider] = struct{}{}
			}
		}
		if h.isPluginFused(pluginID) {
			return PluginStaticModelRefresh{}, ErrPluginFused
		}
	}

	previousAuthModelProviders := make(map[string]struct{})
	if caps.ModelProvider != nil && executorScopeAllowsOAuthModels(caps) {
		for provider := range oldProviders {
			if _, exists := authModelProviders[provider]; !exists {
				previousAuthModelProviders[provider] = struct{}{}
			}
		}
	}

	staticAppendProviders := make(map[string]struct{}, len(oldStaticAppendProviders)+len(newStaticAppendProv))
	for provider := range oldStaticAppendProviders {
		if _, isAuthModel := authModelProviders[provider]; !isAuthModel {
			staticAppendProviders[provider] = struct{}{}
		}
	}
	for provider := range newStaticAppendProv {
		if _, isAuthModel := authModelProviders[provider]; !isAuthModel {
			staticAppendProviders[provider] = struct{}{}
		}
	}

	return PluginStaticModelRefresh{
		PluginID:                   pluginID,
		HasModelProvider:           caps.ModelProvider != nil,
		AuthModelProviders:         authModelProviders,
		PreviousAuthModelProviders: previousAuthModelProviders,
		StaticAppendProviders:      staticAppendProviders,
		StaticClientIDs:            activeStaticClients,
		StaticAppendModelIDs:       newStaticAppendIDs,
	}, nil
}

func (h *Host) executorOwner(manager executorManager, provider string) (isNative bool, ownerPluginID string) {
	if h == nil || manager == nil {
		return false, ""
	}
	existing, okExecutor := manager.Executor(provider)
	if !okExecutor || existing == nil {
		return false, ""
	}
	adapter, okAdapter := existing.(*executorAdapter)
	if !okAdapter || adapter == nil || adapter.host != h {
		return true, ""
	}
	return false, adapter.pluginID
}

func (h *Host) executorOwnedByHigherPriorityPlugin(record capabilityRecord, ownerPluginID string) bool {
	if h == nil || ownerPluginID == "" || ownerPluginID == record.id {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.isPluginFusedLocked(ownerPluginID) {
		return false
	}
	for _, candidate := range h.activeRecordsFromSnapshotLocked(h.Snapshot()) {
		if candidate.id != ownerPluginID {
			continue
		}
		if candidate.priority > record.priority {
			return true
		}
		if candidate.priority == record.priority && candidate.id < record.id {
			return true
		}
		return false
	}
	return false
}

func (h *Host) pluginRegisteredProvidersLocked(pluginID string) map[string]struct{} {
	providers := make(map[string]struct{})
	if registration, ok := h.modelRegistrations[pluginID]; ok && registration.provider != "" {
		providers[registration.provider] = struct{}{}
	}
	for _, registration := range h.pluginModelRegistrations[pluginID] {
		if registration.provider != "" {
			providers[registration.provider] = struct{}{}
		}
	}
	if provider := normalizeProviderID(h.modelProviders[pluginID]); provider != "" {
		providers[provider] = struct{}{}
	}
	for _, provider := range h.modelProviderSets[pluginID] {
		if normalized := normalizeProviderID(provider); normalized != "" {
			providers[normalized] = struct{}{}
		}
	}
	for provider := range h.executorStaticModels[pluginID] {
		if normalized := normalizeProviderID(provider); normalized != "" {
			providers[normalized] = struct{}{}
		}
	}
	return providers
}

// pluginStaticAppendProvidersLocked returns every provider to which pluginID
// currently contributes entries in h.staticAppendProviderModels.
func (h *Host) pluginStaticAppendProvidersLocked(pluginID string) map[string]struct{} {
	providers := make(map[string]struct{})
	for _, reg := range h.pluginRegistrationsLocked(pluginID) {
		if reg.provider == "" {
			continue
		}
		if !reg.hasExecutor || reg.allowsStaticClient || !reg.hasModelProvider {
			providers[reg.provider] = struct{}{}
		}
	}
	for provider := range h.executorStaticModels[pluginID] {
		if normalized := normalizeProviderID(provider); normalized != "" {
			providers[normalized] = struct{}{}
		}
	}
	return providers
}

func (h *Host) selectStaticModelsForPlugin(
	record capabilityRecord,
	provider string,
	models []*registry.ModelInfo,
	manager executorManager,
	modelRegistry modelProviderRegistry,
	providerOwners map[string]string,
) []*registry.ModelInfo {
	if len(models) == 0 {
		return nil
	}
	if h.executorOwnedByHigherPriorityPlugin(record, providerOwners[provider]) {
		return nil
	}
	h.mu.Lock()
	allRegs := h.snapshotModelRegistrationsLocked()
	staticByPlugin := make(map[string]map[string][]*registryModelInfo, len(h.executorStaticModels))
	for pid, byProvider := range h.executorStaticModels {
		if pid == record.id {
			continue
		}
		copied := make(map[string][]*registryModelInfo, len(byProvider))
		for p, ms := range byProvider {
			copied[p] = cloneRegistryModels(ms)
		}
		staticByPlugin[pid] = copied
	}
	h.mu.Unlock()

	claimedModels := make(map[string]struct{})
	claimedProviders := make(map[string]string)
	for _, reg := range allRegs {
		if !reg.hasExecutor && h.providerHasNativeExecutor(manager, reg.provider) {
			for _, model := range reg.models {
				if model != nil {
					if modelID := strings.TrimSpace(model.ID); modelID != "" {
						claimedModels[modelID] = struct{}{}
					}
				}
			}
		}
	}
	for _, reg := range allRegs {
		if reg.pluginID == record.id || !reg.hasExecutor || !reg.allowsStaticClient {
			continue
		}
		if reg.priority < record.priority || (reg.priority == record.priority && reg.pluginID > record.id) {
			continue
		}
		if h.providerHasNativeExecutor(manager, reg.provider) {
			continue
		}
		regModels := reg.models
		if activeStatic := staticByPlugin[reg.pluginID][reg.provider]; len(activeStatic) > 0 {
			regModels = activeStatic
		}
		if len(regModels) == 0 {
			continue
		}
		claimedProviders[reg.provider] = reg.pluginID
		for _, model := range regModels {
			if model != nil {
				if modelID := strings.TrimSpace(model.ID); modelID != "" {
					claimedModels[modelID] = struct{}{}
				}
			}
		}
	}

	if owner := claimedProviders[provider]; owner != "" && owner != record.id {
		return nil
	}
	selected := make([]*registry.ModelInfo, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		modelID := strings.TrimSpace(model.ID)
		if modelID == "" {
			continue
		}
		if _, claimed := claimedModels[modelID]; claimed {
			continue
		}
		if h.modelHasNativeExecutor(manager, modelRegistry, modelID) {
			continue
		}
		claimedModels[modelID] = struct{}{}
		selected = append(selected, cloneRegistryModels([]*registry.ModelInfo{model})...)
	}
	return selected
}

func (h *Host) rebuildAffectedProviderModelsLocked(affectedProviders map[string]struct{}, nativeProviders map[string]bool) {
	if len(affectedProviders) == 0 {
		return
	}
	for provider := range affectedProviders {
		delete(h.providerModels, provider)
		delete(h.staticAppendProviderModels, provider)
	}
	if h.providerModels == nil {
		h.providerModels = make(map[string][]*registryModelInfo)
	}
	if h.staticAppendProviderModels == nil {
		h.staticAppendProviderModels = make(map[string][]*registryModelInfo)
	}
	seenOAuthCatalogProviders := make(map[string]struct{})
	for _, registration := range h.snapshotModelRegistrationsLocked() {
		if _, ok := affectedProviders[registration.provider]; !ok {
			continue
		}
		if !registration.hasExecutor {
			appendModelsForProvider(h.providerModels, registration.provider, registration.models)
			appendModelsForProvider(h.staticAppendProviderModels, registration.provider, registration.models)
			continue
		}
		if registration.allowsStaticClient {
			if nativeProviders[registration.provider] {
				appendModelsForProvider(h.providerModels, registration.provider, registration.models)
				appendModelsForProvider(h.staticAppendProviderModels, registration.provider, registration.models)
				continue
			}
			if selected := h.executorStaticModels[registration.pluginID][registration.provider]; len(selected) > 0 {
				appendModelsForProvider(h.providerModels, registration.provider, selected)
				appendModelsForProvider(h.staticAppendProviderModels, registration.provider, selected)
			}
			continue
		}
		if _, seenCatalog := seenOAuthCatalogProviders[registration.provider]; seenCatalog {
			continue
		}
		seenOAuthCatalogProviders[registration.provider] = struct{}{}
		appendModelsForProvider(h.providerModels, registration.provider, registration.models)
		if !registration.hasModelProvider {
			appendModelsForProvider(h.staticAppendProviderModels, registration.provider, registration.models)
		}
	}
}

func (h *Host) pluginAuthModelCandidateProviders(record capabilityRecord, staticProviders []string, execProvider string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0)
	add := func(raw string) {
		normalized := normalizeProviderID(raw)
		if normalized == "" {
			return
		}
		if _, exists := seen[normalized]; exists {
			return
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	if hasRecordAuthProvider(record) {
		if identifiers, okIDs := h.callRecordAuthProviderIdentifiers(record); okIDs {
			for _, identifier := range identifiers {
				add(identifier)
			}
		}
		for _, prov := range recordAuthProviders(record) {
			if credIDs, okCredIDs := h.callAuthProviderCredentialProviders(record.id, prov); okCredIDs {
				for _, credID := range credIDs {
					add(credID)
				}
			}
		}
	}
	for _, provider := range staticProviders {
		add(provider)
	}
	add(execProvider)
	return out
}

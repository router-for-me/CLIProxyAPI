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
	PeerStaticAppendProviders  map[string]struct{}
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

// EnabledPluginIDs returns the IDs of active, non-fused plugins in the current
// runtime snapshot ordered by descending priority (breaking ties by ascending ID).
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
	sortRecords(records)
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

// RefreshPluginStaticModels refreshes the target plugin's static model catalog
// without invoking other plugins or restarting any plugin process, then
// re-arbitrates cross-plugin static executor priority across cached catalogs to
// preserve startup RegisterExecutors semantics. When withExecutorLock is non-nil,
// executor ownership checks and manager/registry commit operations run serialized
// inside it.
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
		execProvider           string
		okExecProvider         bool
		hasFreshExecIdentifier bool
		freshExecIdentifier    string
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
				freshExecIdentifier = normalizeProviderID(identifier)
				hasFreshExecIdentifier = true
				execProvider = freshExecIdentifier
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
	var (
		hasFreshOAuthProviders bool
		freshOAuthProviders    []string
	)
	if caps.Executor != nil && executorScopeAllowsOAuthModels(caps) && hasRecordAuthProvider(record) {
		freshOAuthProviders = h.recordOAuthExecutorProviders(record)
		hasFreshOAuthProviders = true
		if h.isPluginFused(pluginID) {
			return PluginStaticModelRefresh{}, ErrPluginFused
		}
	}

	if errCtx := ctx.Err(); errCtx != nil {
		return PluginStaticModelRefresh{}, errCtx
	}

	commitOutcome, errCommit := h.commitArbitratedExecutorState(
		ctx,
		pluginCatalogRefreshPatch{
			apply:                  true,
			pluginID:               pluginID,
			record:                 record,
			oldProviders:           oldProviders,
			regsForPlugin:          regsForPlugin,
			providersForPlugin:     providersForPlugin,
			okExecProvider:         okExecProvider,
			execProvider:           execProvider,
			hasFreshExecIdentifier: hasFreshExecIdentifier,
			freshExecIdentifier:    freshExecIdentifier,
			hasFreshOAuthProviders: hasFreshOAuthProviders,
			freshOAuthProviders:    freshOAuthProviders,
		},
		manager,
		modelRegistry,
		withExecutorLock,
	)
	if errCommit != nil {
		return PluginStaticModelRefresh{}, errCommit
	}
	activeStaticClients := commitOutcome.activeStaticClients
	newStaticAppendIDs := commitOutcome.newStaticAppendIDs
	newStaticAppendProv := commitOutcome.newStaticAppendProv
	changedStaticAppendProvSet := commitOutcome.changedStaticAppendProvSet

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

	peerStaticAppendProviders := make(map[string]struct{})
	for provider := range changedStaticAppendProvSet {
		if _, isOwn := staticAppendProviders[provider]; isOwn {
			continue
		}
		if _, isAuthModel := authModelProviders[provider]; isAuthModel {
			continue
		}
		peerStaticAppendProviders[provider] = struct{}{}
	}

	return PluginStaticModelRefresh{
		PluginID:                   pluginID,
		HasModelProvider:           caps.ModelProvider != nil,
		AuthModelProviders:         authModelProviders,
		PreviousAuthModelProviders: previousAuthModelProviders,
		StaticAppendProviders:      staticAppendProviders,
		PeerStaticAppendProviders:  peerStaticAppendProviders,
		StaticClientIDs:            activeStaticClients,
		StaticAppendModelIDs:       newStaticAppendIDs,
	}, nil
}

type pluginCatalogRefreshPatch struct {
	apply                  bool
	pluginID               string
	record                 capabilityRecord
	oldProviders           map[string]struct{}
	regsForPlugin          []pluginModelRegistration
	providersForPlugin     []string
	okExecProvider         bool
	execProvider           string
	hasFreshExecIdentifier bool
	freshExecIdentifier    string
	hasFreshOAuthProviders bool
	freshOAuthProviders    []string
}

type arbitratedCommitOutcome struct {
	activeStaticClients        []string
	newStaticAppendIDs         map[string]struct{}
	newStaticAppendProv        map[string]struct{}
	changedStaticAppendProvSet map[string]struct{}
}

// ProviderHasNativeExecutor reports whether provider currently has a non-host
// (native) executor registered in manager.
func (h *Host) ProviderHasNativeExecutor(manager executorManager, provider string) bool {
	if h == nil || manager == nil {
		return false
	}
	provider = normalizeProviderID(provider)
	if provider == "" {
		return false
	}
	return h.providerHasNativeExecutor(manager, provider)
}

// StaticExecutorReArbitration describes the updated static executor state for an
// optional target pluginID and any providers whose static-append models changed.
type StaticExecutorReArbitration struct {
	StaticClientIDs              []string
	StaticAppendProviders        map[string]struct{}
	StaticAppendModelIDs         map[string]struct{}
	ChangedStaticAppendProviders map[string]struct{}
}

// ReArbitrateStaticExecutors re-evaluates global static executor priority across
// cached plugin catalogs and current native model registrations without invoking
// any plugin methods.
func (h *Host) ReArbitrateStaticExecutors(
	ctx context.Context,
	pluginID string,
	manager executorManager,
	modelRegistry modelProviderRegistry,
	withExecutorLock func(func()),
) (StaticExecutorReArbitration, error) {
	if h == nil || manager == nil {
		return StaticExecutorReArbitration{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errCtx := ctx.Err(); errCtx != nil {
		return StaticExecutorReArbitration{}, errCtx
	}
	outcome, errCommit := h.commitArbitratedExecutorState(
		ctx,
		pluginCatalogRefreshPatch{pluginID: strings.TrimSpace(pluginID)},
		manager,
		modelRegistry,
		withExecutorLock,
	)
	if errCommit != nil {
		return StaticExecutorReArbitration{}, errCommit
	}
	return StaticExecutorReArbitration{
		StaticClientIDs:              outcome.activeStaticClients,
		StaticAppendProviders:        outcome.newStaticAppendProv,
		StaticAppendModelIDs:         outcome.newStaticAppendIDs,
		ChangedStaticAppendProviders: outcome.changedStaticAppendProvSet,
	}, nil
}

func (h *Host) commitArbitratedExecutorState(
	ctx context.Context,
	patch pluginCatalogRefreshPatch,
	manager executorManager,
	modelRegistry modelProviderRegistry,
	withExecutorLock func(func()),
) (arbitratedCommitOutcome, error) {
	outcome := arbitratedCommitOutcome{
		newStaticAppendIDs:         make(map[string]struct{}),
		newStaticAppendProv:        make(map[string]struct{}),
		changedStaticAppendProvSet: make(map[string]struct{}),
	}
	var commitErr error
	runCommit := func() {
		if errCtx := ctx.Err(); errCtx != nil {
			commitErr = errCtx
			return
		}

		if manager == nil {
			if !patch.apply {
				return
			}
			affectedProviders := make(map[string]struct{}, len(patch.oldProviders)+len(patch.providersForPlugin)+1)
			for provider := range patch.oldProviders {
				affectedProviders[provider] = struct{}{}
			}
			for _, provider := range patch.providersForPlugin {
				if provider != "" {
					affectedProviders[provider] = struct{}{}
				}
			}
			if patch.execProvider != "" {
				affectedProviders[patch.execProvider] = struct{}{}
			}

			h.mu.Lock()
			if errCtx := ctx.Err(); errCtx != nil {
				h.mu.Unlock()
				commitErr = errCtx
				return
			}
			if h.isPluginFusedLocked(patch.pluginID) {
				h.mu.Unlock()
				commitErr = ErrPluginFused
				return
			}
			if !h.recordCurrentLocked(patch.record) {
				h.mu.Unlock()
				commitErr = ErrPluginNotFound
				return
			}
			h.applyRefreshedPluginCatalogLocked(
				patch.pluginID,
				patch.regsForPlugin,
				patch.providersForPlugin,
				patch.hasFreshExecIdentifier,
				patch.freshExecIdentifier,
				patch.hasFreshOAuthProviders,
				patch.freshOAuthProviders,
			)
			clientPrefix := "plugin:" + patch.pluginID + ":"
			for clientID := range h.executorModelClientIDs {
				if strings.HasPrefix(clientID, clientPrefix) && strings.HasSuffix(clientID, ":executor") {
					outcome.activeStaticClients = append(outcome.activeStaticClients, clientID)
				}
			}
			h.rebuildAffectedProviderModelsLocked(affectedProviders, nil)
			outcome.newStaticAppendProv = h.pluginStaticAppendProvidersLocked(patch.pluginID)
			outcome.newStaticAppendIDs = h.pluginStaticAppendModelIDsLocked(patch.pluginID, nil)
			h.mu.Unlock()
			sort.Strings(outcome.activeStaticClients)
			return
		}

		var (
			finalPlan               executorArbitrationPlan
			finalStaleProviders     []string
			finalStaleModelClients  []string
			finalPrevModelClients   map[string]struct{}
			finalPrevExecStaticMods map[string]map[string][]*registryModelInfo
		)

		for {
			h.mu.Lock()
			if errCtx := ctx.Err(); errCtx != nil {
				h.mu.Unlock()
				commitErr = errCtx
				return
			}
			if patch.apply {
				if h.isPluginFusedLocked(patch.pluginID) {
					h.mu.Unlock()
					commitErr = ErrPluginFused
					return
				}
				if !h.recordCurrentLocked(patch.record) {
					h.mu.Unlock()
					commitErr = ErrPluginNotFound
					return
				}
			}

			commitSnap := h.Snapshot()
			records := h.activeRecordsFromSnapshotLocked(commitSnap)
			sortRecords(records)

			workingModelRegs := make(map[string]pluginModelRegistration, len(h.modelRegistrations)+1)
			for pid, reg := range h.modelRegistrations {
				reg.models = cloneRegistryModels(reg.models)
				workingModelRegs[pid] = reg
			}
			workingPluginModelRegs := make(map[string][]pluginModelRegistration, len(h.pluginModelRegistrations)+1)
			for pid, regs := range h.pluginModelRegistrations {
				copied := make([]pluginModelRegistration, len(regs))
				for i, reg := range regs {
					reg.models = cloneRegistryModels(reg.models)
					copied[i] = reg
				}
				workingPluginModelRegs[pid] = copied
			}
			workingModelProviders := make(map[string]string, len(h.modelProviders)+1)
			for pid, prov := range h.modelProviders {
				workingModelProviders[pid] = normalizeProviderID(prov)
			}
			workingExecIdentifiers := make(map[string]string, len(h.executorIdentifiers)+1)
			for pid, ident := range h.executorIdentifiers {
				workingExecIdentifiers[pid] = normalizeProviderID(ident)
			}
			workingOAuthProviders := make(map[string][]string, len(h.executorOAuthProviders)+1)
			for pid, provs := range h.executorOAuthProviders {
				workingOAuthProviders[pid] = cloneStringSlice(provs)
			}

			if patch.apply {
				if len(patch.regsForPlugin) > 0 {
					firstReg := patch.regsForPlugin[0]
					firstReg.models = cloneRegistryModels(firstReg.models)
					workingModelRegs[patch.pluginID] = firstReg
					copiedRegs := make([]pluginModelRegistration, len(patch.regsForPlugin))
					for i, reg := range patch.regsForPlugin {
						reg.models = cloneRegistryModels(reg.models)
						copiedRegs[i] = reg
					}
					workingPluginModelRegs[patch.pluginID] = copiedRegs
					workingModelProviders[patch.pluginID] = normalizeProviderID(patch.providersForPlugin[0])
				} else {
					delete(workingModelRegs, patch.pluginID)
					delete(workingPluginModelRegs, patch.pluginID)
					delete(workingModelProviders, patch.pluginID)
				}
				if patch.hasFreshExecIdentifier {
					if patch.freshExecIdentifier != "" {
						workingExecIdentifiers[patch.pluginID] = patch.freshExecIdentifier
					} else {
						delete(workingExecIdentifiers, patch.pluginID)
					}
				}
				if patch.hasFreshOAuthProviders {
					if len(patch.freshOAuthProviders) > 0 {
						workingOAuthProviders[patch.pluginID] = cloneStringSlice(patch.freshOAuthProviders)
					} else {
						delete(workingOAuthProviders, patch.pluginID)
					}
				}
			}

			fused := make(map[string]bool, len(records))
			for _, candidate := range records {
				fused[candidate.id] = h.isPluginFusedLocked(candidate.id)
			}

			trackedExecutorProviders := make([]string, 0, len(h.executorProviders))
			for provider := range h.executorProviders {
				if provider != "" {
					trackedExecutorProviders = append(trackedExecutorProviders, provider)
				}
			}
			h.mu.Unlock()

			// Fallback scan for any peer executor whose provider identifier was not
			// cached (e.g., direct test invocation without prior RegisterExecutors).
			needsFallbackScan := false
			for _, candidate := range records {
				if (patch.apply && candidate.id == patch.pluginID) || candidate.plugin.Capabilities.Executor == nil || fused[candidate.id] {
					continue
				}
				candAllowsStatic := executorScopeAllowsStaticModels(candidate.plugin.Capabilities)
				modelProv := workingModelProviders[candidate.id]
				if modelProv == "" {
					modelProv = normalizeProviderID(workingModelRegs[candidate.id].provider)
				}
				identProv := workingExecIdentifiers[candidate.id]
				if (modelProv == "" && identProv == "") || (!candAllowsStatic && len(workingOAuthProviders[candidate.id]) == 0) {
					needsFallbackScan = true
					break
				}
			}
			var existingProvidersByPlugin map[string][]string
			if needsFallbackScan && len(trackedExecutorProviders) > 0 {
				sort.Strings(trackedExecutorProviders)
				existingProvidersByPlugin = make(map[string][]string)
				for _, prov := range trackedExecutorProviders {
					isNative, ownerID := h.executorOwner(manager, prov)
					if !isNative && ownerID != "" {
						existingProvidersByPlugin[ownerID] = append(existingProvidersByPlugin[ownerID], prov)
					}
				}
			}

			primaryRegByPlugin := make(map[string]pluginModelRegistration, len(records))
			allRegsByPlugin := make(map[string][]pluginModelRegistration, len(records))
			execProviderByPlugin := make(map[string]string, len(records))
			oauthProvsByPlugin := make(map[string][]string, len(records))
			for _, candidate := range records {
				primaryRegByPlugin[candidate.id] = workingModelRegs[candidate.id]
				allRegsByPlugin[candidate.id] = pluginRegistrationsFromMaps(candidate.id, workingModelRegs, workingPluginModelRegs)
				if candidate.plugin.Capabilities.Executor == nil || fused[candidate.id] {
					continue
				}
				candAllowsStatic := executorScopeAllowsStaticModels(candidate.plugin.Capabilities)
				if patch.apply && candidate.id == patch.pluginID {
					if patch.okExecProvider {
						execProviderByPlugin[candidate.id] = patch.execProvider
					}
					if len(workingOAuthProviders[candidate.id]) > 0 {
						oauthProvsByPlugin[candidate.id] = workingOAuthProviders[candidate.id]
					}
					continue
				}
				modelProv := workingModelProviders[candidate.id]
				if modelProv == "" {
					modelProv = normalizeProviderID(workingModelRegs[candidate.id].provider)
				}
				identProv := workingExecIdentifiers[candidate.id]
				var resolved string
				if candAllowsStatic {
					resolved = modelProv
					if resolved == "" {
						resolved = identProv
					}
				} else {
					resolved = identProv
					if resolved == "" {
						resolved = modelProv
					}
				}
				if resolved == "" && len(existingProvidersByPlugin[candidate.id]) > 0 {
					resolved = existingProvidersByPlugin[candidate.id][0]
				}
				if resolved != "" {
					execProviderByPlugin[candidate.id] = resolved
				}
				if len(workingOAuthProviders[candidate.id]) > 0 {
					oauthProvsByPlugin[candidate.id] = workingOAuthProviders[candidate.id]
				} else if !candAllowsStatic && len(existingProvidersByPlugin[candidate.id]) > 0 {
					oauthProvsByPlugin[candidate.id] = existingProvidersByPlugin[candidate.id]
				}
			}

			allRegistrations := snapshotModelRegistrationsFromMaps(workingModelRegs, workingPluginModelRegs)
			plan := h.planExecutorState(executorArbitrationInput{
				records:              records,
				fused:                fused,
				registrations:        allRegistrations,
				primaryRegByPlugin:   primaryRegByPlugin,
				allRegsByPlugin:      allRegsByPlugin,
				execProviderByPlugin: execProviderByPlugin,
				oauthProvsByPlugin:   oauthProvsByPlugin,
			}, manager, modelRegistry)

			h.mu.Lock()
			if errCtx := ctx.Err(); errCtx != nil {
				h.mu.Unlock()
				commitErr = errCtx
				return
			}
			if patch.apply {
				if h.isPluginFusedLocked(patch.pluginID) {
					h.mu.Unlock()
					commitErr = ErrPluginFused
					return
				}
				if !h.recordCurrentLocked(patch.record) {
					h.mu.Unlock()
					commitErr = ErrPluginNotFound
					return
				}
			}
			fusedChanged := false
			for _, candidate := range records {
				if h.isPluginFusedLocked(candidate.id) != fused[candidate.id] {
					fusedChanged = true
					break
				}
			}
			if h.Snapshot() != commitSnap || fusedChanged {
				h.mu.Unlock()
				continue
			}

			prevStaticAppend := h.staticAppendProviderModels
			finalPrevModelClients = make(map[string]struct{}, len(h.executorModelClientIDs))
			for clientID := range h.executorModelClientIDs {
				finalPrevModelClients[clientID] = struct{}{}
			}
			finalPrevExecStaticMods = h.executorStaticModels

			if patch.apply {
				h.applyRefreshedPluginCatalogLocked(
					patch.pluginID,
					patch.regsForPlugin,
					patch.providersForPlugin,
					patch.hasFreshExecIdentifier,
					patch.freshExecIdentifier,
					patch.hasFreshOAuthProviders,
					patch.freshOAuthProviders,
				)
			}

			h.providerModels = make(map[string][]*registryModelInfo, len(plan.providerModels))
			for provider, models := range plan.providerModels {
				h.providerModels[provider] = cloneRegistryModels(models)
			}
			h.staticAppendProviderModels = make(map[string][]*registryModelInfo, len(plan.staticAppendProviderModels))
			for provider, models := range plan.staticAppendProviderModels {
				h.staticAppendProviderModels[provider] = cloneRegistryModels(models)
			}
			h.executorStaticModels = make(map[string]map[string][]*registryModelInfo, len(plan.executorStaticModels))
			for pid, byProvider := range plan.executorStaticModels {
				copied := make(map[string][]*registryModelInfo, len(byProvider))
				for provider, models := range byProvider {
					copied[provider] = cloneRegistryModels(models)
				}
				h.executorStaticModels[pid] = copied
			}

			finalStaleProviders = make([]string, 0)
			for provider := range h.executorProviders {
				if _, okProvider := plan.nextProviders[provider]; !okProvider {
					finalStaleProviders = append(finalStaleProviders, provider)
				}
			}
			h.executorProviders = plan.nextProviders

			nextModelClients := plan.nextModelClients
			if nextModelClients == nil {
				nextModelClients = make(map[string]struct{})
			}
			finalStaleModelClients = make([]string, 0)
			for clientID := range h.executorModelClientIDs {
				if _, okClient := nextModelClients[clientID]; !okClient {
					finalStaleModelClients = append(finalStaleModelClients, clientID)
				}
			}
			h.executorModelClientIDs = nextModelClients

			if patch.pluginID != "" {
				outcome.activeStaticClients = outcome.activeStaticClients[:0]
				clientPrefix := "plugin:" + patch.pluginID + ":"
				for clientID := range h.executorModelClientIDs {
					if strings.HasPrefix(clientID, clientPrefix) && strings.HasSuffix(clientID, ":executor") {
						outcome.activeStaticClients = append(outcome.activeStaticClients, clientID)
					}
				}
				outcome.newStaticAppendProv = h.pluginStaticAppendProvidersLocked(patch.pluginID)
				outcome.newStaticAppendIDs = h.pluginStaticAppendModelIDsLocked(patch.pluginID, plan.nativeProviders)
			}

			outcome.changedStaticAppendProvSet = make(map[string]struct{})
			for provider, prevModels := range prevStaticAppend {
				if !registryModelIDsEqual(prevModels, h.staticAppendProviderModels[provider]) {
					outcome.changedStaticAppendProvSet[provider] = struct{}{}
				}
			}
			for provider, nextModels := range h.staticAppendProviderModels {
				if _, already := outcome.changedStaticAppendProvSet[provider]; already {
					continue
				}
				if !registryModelIDsEqual(prevStaticAppend[provider], nextModels) {
					outcome.changedStaticAppendProvSet[provider] = struct{}{}
				}
			}

			finalPlan = plan
			h.mu.Unlock()
			break
		}

		// Apply executor and registry updates in zero-gap order:
		// 1. Register newly promoted or transferred executors.
		// 2a. Publish newly promoted or expanded static model clients (and union
		//     sets for clients that both add and remove models) before shrinking any
		//     existing client so shared models never drop to zero providers.
		// 2b. Commit final shrunk static model clients.
		// 3. Unregister stale static model clients.
		// 4. Unregister stale plugin executors.
		for _, reg := range finalPlan.executorRegistrations {
			if reg.adapter == nil || reg.provider == "" {
				continue
			}
			existing, okExisting := manager.Executor(reg.provider)
			if okExisting && existing != nil {
				if !h.ownsExecutor(existing) {
					continue
				}
				if h.executorAdapterMatches(existing, reg.adapter) {
					continue
				}
			}
			manager.RegisterExecutor(reg.adapter)
		}
		if modelRegistry != nil {
			var shrinkRegistrations []modelClientRegistration
			for _, reg := range finalPlan.modelClientRegistrations {
				_, hadClient := finalPrevModelClients[reg.clientID]
				prevModels := finalPrevExecStaticMods[reg.pluginID][reg.provider]
				if (!patch.apply || reg.pluginID != patch.pluginID) && hadClient && registryModelIDsEqual(prevModels, reg.models) {
					continue
				}
				hasAdded, hasRemoved := diffRegistryModelIDs(prevModels, reg.models)
				if !hasRemoved {
					modelRegistry.RegisterClient(reg.clientID, reg.provider, reg.models)
					continue
				}
				if hasAdded {
					modelRegistry.RegisterClient(reg.clientID, reg.provider, mergeRegistryModels(reg.models, prevModels))
				}
				shrinkRegistrations = append(shrinkRegistrations, reg)
			}
			for _, reg := range shrinkRegistrations {
				modelRegistry.RegisterClient(reg.clientID, reg.provider, reg.models)
			}
			sort.Strings(finalStaleModelClients)
			for _, clientID := range finalStaleModelClients {
				modelRegistry.UnregisterClient(clientID)
			}
		}
		sort.Strings(finalStaleProviders)
		for _, staleProv := range finalStaleProviders {
			existing, okExisting := manager.Executor(staleProv)
			if okExisting && h.ownsExecutor(existing) {
				manager.UnregisterExecutor(staleProv)
			}
		}
		sort.Strings(outcome.activeStaticClients)
	}

	if withExecutorLock != nil {
		withExecutorLock(runCommit)
	} else {
		runCommit()
	}
	if commitErr != nil {
		return arbitratedCommitOutcome{}, commitErr
	}
	return outcome, nil
}

func diffRegistryModelIDs(prevModels, nextModels []*registryModelInfo) (hasAdded bool, hasRemoved bool) {
	prevSet := make(map[string]struct{}, len(prevModels))
	for _, m := range prevModels {
		if m != nil {
			if id := strings.TrimSpace(m.ID); id != "" {
				prevSet[id] = struct{}{}
			}
		}
	}
	nextSet := make(map[string]struct{}, len(nextModels))
	for _, m := range nextModels {
		if m != nil {
			if id := strings.TrimSpace(m.ID); id != "" {
				nextSet[id] = struct{}{}
				if _, existed := prevSet[id]; !existed {
					hasAdded = true
				}
			}
		}
	}
	for id := range prevSet {
		if _, exists := nextSet[id]; !exists {
			hasRemoved = true
			break
		}
	}
	return hasAdded, hasRemoved
}

func mergeRegistryModels(primary, fallback []*registryModelInfo) []*registryModelInfo {
	merged := make([]*registryModelInfo, 0, len(primary)+len(fallback))
	seen := make(map[string]struct{}, len(primary)+len(fallback))
	appendUnique := func(models []*registryModelInfo) {
		for _, m := range models {
			if m == nil {
				continue
			}
			id := strings.TrimSpace(m.ID)
			if id == "" {
				continue
			}
			if _, exists := seen[id]; exists {
				continue
			}
			seen[id] = struct{}{}
			merged = append(merged, cloneRegistryModels([]*registryModelInfo{m})...)
		}
	}
	appendUnique(primary)
	appendUnique(fallback)
	return merged
}

func (h *Host) applyRefreshedPluginCatalogLocked(
	pluginID string,
	regsForPlugin []pluginModelRegistration,
	providersForPlugin []string,
	hasFreshExecIdentifier bool,
	freshExecIdentifier string,
	hasFreshOAuthProviders bool,
	freshOAuthProviders []string,
) {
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
	if hasFreshExecIdentifier {
		if freshExecIdentifier != "" {
			if h.executorIdentifiers == nil {
				h.executorIdentifiers = make(map[string]string)
			}
			h.executorIdentifiers[pluginID] = freshExecIdentifier
		} else {
			delete(h.executorIdentifiers, pluginID)
		}
	}
	if hasFreshOAuthProviders {
		if len(freshOAuthProviders) > 0 {
			if h.executorOAuthProviders == nil {
				h.executorOAuthProviders = make(map[string][]string)
			}
			h.executorOAuthProviders[pluginID] = cloneStringSlice(freshOAuthProviders)
		} else {
			delete(h.executorOAuthProviders, pluginID)
		}
	}
}

func (h *Host) pluginStaticAppendModelIDsLocked(pluginID string, nativeProviders map[string]bool) map[string]struct{} {
	out := make(map[string]struct{})
	for _, reg := range h.pluginRegistrationsLocked(pluginID) {
		if !reg.hasExecutor {
			for _, m := range reg.models {
				if m != nil && strings.TrimSpace(m.ID) != "" {
					out[strings.TrimSpace(m.ID)] = struct{}{}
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
					out[strings.TrimSpace(m.ID)] = struct{}{}
				}
			}
			continue
		}
		if !reg.hasModelProvider {
			for _, m := range reg.models {
				if m != nil && strings.TrimSpace(m.ID) != "" {
					out[strings.TrimSpace(m.ID)] = struct{}{}
				}
			}
		}
	}
	return out
}

func (h *Host) executorAdapterMatches(existing any, target *executorAdapter) bool {
	if h == nil || target == nil {
		return false
	}
	adapter, okAdapter := existing.(*executorAdapter)
	if !okAdapter || adapter == nil {
		return false
	}
	return adapter.host == h &&
		adapter.pluginID == target.pluginID &&
		adapter.provider == target.provider &&
		adapter.path == target.path &&
		adapter.version == target.version
}

func registryModelIDsEqual(a, b []*registryModelInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		var idA, idB string
		if a[i] != nil {
			idA = strings.TrimSpace(a[i].ID)
		}
		if b[i] != nil {
			idB = strings.TrimSpace(b[i].ID)
		}
		if idA != idB {
			return false
		}
	}
	return true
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

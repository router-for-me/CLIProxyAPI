package auth

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
)

// SetRetryConfig updates additional credential retry rounds, the per-round credential limit, and the cooldown wait interval.
func (m *Manager) SetRetryConfig(retry int, maxRetryInterval time.Duration, maxRetryCredentials int) {
	if m == nil {
		return
	}
	if retry < 0 {
		retry = 0
	}
	if maxRetryCredentials < 0 {
		maxRetryCredentials = 0
	}
	if maxRetryInterval < 0 {
		maxRetryInterval = 0
	}
	m.requestRetry.Store(int32(retry))
	m.maxRetryCredentials.Store(int32(maxRetryCredentials))
	m.maxRetryInterval.Store(maxRetryInterval.Nanoseconds())
}

// unwrapProviderExecutor follows ExecutorUnwrapper chains to the innermost
// executor. A nil result or a cycle returns the last non-nil executor.
// A visited bound prevents unbounded traversal on malformed chains.
func unwrapProviderExecutor(executor ProviderExecutor) ProviderExecutor {
	visited := make(map[ProviderExecutor]struct{})
	for executor != nil {
		// Only comparable values can be hashed; non-comparable innermost
		// executors are returned directly to avoid a panic.
		if !reflect.ValueOf(executor).Comparable() {
			return executor
		}
		if _, seen := visited[executor]; seen {
			return executor
		}
		visited[executor] = struct{}{}
		unwrapper, ok := executor.(ExecutorUnwrapper)
		if !ok || unwrapper == nil {
			return executor
		}
		inner := unwrapper.Unwrap()
		if inner == nil || sameExecutor(inner, executor) {
			return executor
		}
		executor = inner
	}
	return nil
}

// sameExecutor reports whether two executors are the same published or owned
// instance without panicking on non-comparable values.
func sameExecutor(a, b ProviderExecutor) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !reflect.ValueOf(a).Comparable() || !reflect.ValueOf(b).Comparable() {
		return false
	}
	return a == b
}

// ExecutorRevision returns the monotonic revision for a provider's executor
// registration. Each RegisterExecutor and UnregisterExecutor advances it.
func (m *Manager) ExecutorRevision(provider string) uint64 {
	if m == nil {
		return 0
	}
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.executorRevisions[provider]
}

// RegisterExecutor registers a provider executor with the manager.
func (m *Manager) RegisterExecutor(executor ProviderExecutor) {
	m.RegisterExecutorWithRevision(executor)
}

// RegisterExecutorWithRevision registers a provider executor and returns the
// provider's executor revision captured under the same lock as publication,
// so callers can correlate the revision with this exact registration.
func (m *Manager) RegisterExecutorWithRevision(executor ProviderExecutor) uint64 {
	if executor == nil {
		return 0
	}
	provider := strings.ToLower(strings.TrimSpace(executor.Identifier()))
	if provider == "" {
		return 0
	}

	var replaced ProviderExecutor
	var toReschedule []string
	var revision uint64
	m.mu.Lock()
	replaced = m.executors[provider]
	m.executors[provider] = executor
	if m.executorRevisions == nil {
		m.executorRevisions = make(map[string]uint64)
	}
	m.executorRevisions[provider]++
	revision = m.executorRevisions[provider]
	for id, auth := range m.auths {
		if auth != nil && strings.EqualFold(executorKeyFromAuth(auth), provider) {
			toReschedule = append(toReschedule, id)
		}
	}
	m.mu.Unlock()

	for _, id := range toReschedule {
		m.queueRefreshReschedule(id)
	}

	if replaced == nil || sameExecutor(replaced, executor) {
		return revision
	}
	replacedOwned := unwrapProviderExecutor(replaced)
	executorOwned := unwrapProviderExecutor(executor)
	// Rewrapping the identical owned executor must not close its sessions.
	if replacedOwned != nil && sameExecutor(replacedOwned, executorOwned) {
		return revision
	}
	if replacedOwned != nil && executorOwned != nil && !sameExecutor(replacedOwned, executorOwned) {
		if sharer, ok := replacedOwned.(ExecutionSessionSharer); ok && sharer != nil && sharer.SharesExecutionSessionsWith(executorOwned) {
			return revision
		}
	}
	if sharer, ok := replaced.(ExecutionSessionSharer); ok && sharer != nil && sharer.SharesExecutionSessionsWith(executor) {
		return revision
	}
	if closer, ok := replaced.(ExecutionSessionCloser); ok && closer != nil {
		closer.CloseExecutionSession(CloseAllExecutionSessionsID)
		return revision
	}
	if replacedOwned != nil && !sameExecutor(replacedOwned, replaced) {
		if closer, ok := replacedOwned.(ExecutionSessionCloser); ok && closer != nil {
			closer.CloseExecutionSession(CloseAllExecutionSessionsID)
		}
	}
	return revision
}

// UnregisterExecutor removes the executor associated with the provider key.
func (m *Manager) UnregisterExecutor(provider string) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return
	}
	m.mu.Lock()
	delete(m.executors, provider)
	if m.executorRevisions == nil {
		m.executorRevisions = make(map[string]uint64)
	}
	m.executorRevisions[provider]++
	m.mu.Unlock()
}

// Register inserts a new auth entry into the manager.
func (m *Manager) Register(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth == nil {
		return nil, nil
	}
	NormalizeCredentialMetadata(auth.Metadata)
	if errWeight := ValidateAuthWeight(auth); errWeight != nil {
		return nil, fmt.Errorf("register auth: %w", errWeight)
	}
	if auth.ID == "" {
		auth.ID = uuid.NewString()
	}
	releaseMutation, errMutation := m.lockAuthMutationContext(ctx, auth.ID)
	if errMutation != nil {
		return nil, errMutation
	}
	defer releaseMutation()
	return m.registerLocked(ctx, auth, releaseMutation)
}

// RegisterFileSnapshotIfAbsent registers an unversioned file-synthesized auth
// snapshot only if no runtime auth with the same ID exists and the backing file
// on disk still matches the snapshot, all verified under the per-auth mutation
// lock. When an auth already exists under the lock, it returns a clone of that
// existing auth with exists=true without overwriting it or bumping its
// registration epoch. When the auth is still absent but the snapshot no longer
// matches disk, it returns (nil, false, nil).
func (m *Manager) RegisterFileSnapshotIfAbsent(ctx context.Context, auth *Auth) (registered *Auth, exists bool, err error) {
	if m == nil || auth == nil {
		return nil, false, nil
	}
	NormalizeCredentialMetadata(auth.Metadata)
	if errWeight := ValidateAuthWeight(auth); errWeight != nil {
		return nil, false, fmt.Errorf("register auth: %w", errWeight)
	}
	if auth.ID == "" {
		auth.ID = uuid.NewString()
	}
	releaseMutation, errMutation := m.lockAuthMutationContext(ctx, auth.ID)
	if errMutation != nil {
		return nil, false, errMutation
	}
	defer releaseMutation()

	m.mu.RLock()
	existing, ok := m.auths[auth.ID]
	var existingClone *Auth
	if ok && existing != nil {
		existingClone = existing.Clone()
	}
	m.mu.RUnlock()
	if existingClone != nil {
		return existingClone, true, nil
	}
	// Validate file snapshot freshness under the per-auth mutation gate
	// without holding m.mu across filesystem I/O.
	if auth.HasFileSnapshot() && !auth.FileSnapshotMatchesDisk() {
		return nil, false, nil
	}
	registered, err = m.registerLocked(ctx, auth, releaseMutation)
	return registered, false, err
}

func (m *Manager) registerLocked(ctx context.Context, auth *Auth, releaseMutation func()) (*Auth, error) {
	auth.localModelManager = nil
	if m.usesPublishedModelRoutes(auth) {
		auth.localModelManager = m
	}
	now := time.Now()
	if auth.Generation == 0 {
		auth.Generation = 1
	}
	if auth.CreatedAt.IsZero() {
		auth.CreatedAt = now
	}
	auth.LastRefreshedAt = auth.EffectiveLastRefreshedAt()
	if auth.AdoptedAt.IsZero() {
		auth.AdoptedAt = now
	}
	if auth.AdoptedGrantHash == "" {
		auth.AdoptedGrantHash = AuthGrantFingerprint(auth)
	}
	auth.UpdatedAt = now
	cooldownStateChanged := normalizeModelStates(auth)
	seedInitialForceCooldownDeadlines(auth)
	if auth.Disabled || auth.Status == StatusDisabled {
		cooldownStateChanged = clearCooldownStateForAuth(auth, now) || cooldownStateChanged
	} else if m.cooldownDisabledForAuth(auth) {
		cooldownStateChanged = clearDisabledCooldownStateForAuth(auth, now) || cooldownStateChanged
	} else if m.devinModelLevelCoolingEnabled() {
		cooldownStateChanged = RescopeDevinCredentialQuotaForModelCooling(auth, now) || cooldownStateChanged
	}
	auth.EnsureIndex()
	m.mu.Lock()
	if m.authEpochs == nil {
		m.authEpochs = make(map[string]uint64)
	}
	if m.authEpochs[auth.ID] != 0 && strings.EqualFold(auth.Provider, "antigravity") {
		// Invalidate the old snapshot before saving the replacement. The auth
		// mutation gate also excludes publication from the old registration.
		prevEpoch := m.authEpochs[auth.ID]
		if existing, exists := m.auths[auth.ID]; exists && existing != nil && existing.RegistrationEpoch > prevEpoch {
			prevEpoch = existing.RegistrationEpoch
		}
		m.mu.Unlock()
		if errInvalidate := invalidateLocalAntigravityModelEnums(ctx, m.AntigravitySuppressionOwnerID(), antigravityEnumInvalidation{auth: auth, maxEpoch: prevEpoch}); errInvalidate != nil {
			return nil, fmt.Errorf("register auth %s: invalidate model enums: %w", auth.ID, errInvalidate)
		}
		auth.antigravityEnumRegistration = newAntigravityEnumRegistration()
		m.mu.Lock()
	}
	prevAuthEpoch, hadPrevAuthEpoch := m.authEpochs[auth.ID]
	if existing, exists := m.auths[auth.ID]; exists && existing != nil && existing.RegistrationEpoch > m.authEpochs[auth.ID] {
		m.authEpochs[auth.ID] = existing.RegistrationEpoch
	}
	if auth.RegistrationEpoch > m.authEpochs[auth.ID] {
		m.authEpochs[auth.ID] = auth.RegistrationEpoch
	}
	m.authEpochs[auth.ID]++
	if auth.RegistrationEpoch != 0 {
		auth.CopilotCatalog = nil
	}
	auth.RegistrationEpoch = m.authEpochs[auth.ID]
	resetAuthExecutionSeqWatermarks(auth)
	auth.antigravitySuppressionOwner = m.AntigravitySuppressionOwnerID()
	if strings.EqualFold(auth.Provider, "antigravity") {
		auth.antigravityEnumRegistrationID = newAntigravityEnumRegistrationID()
	} else {
		auth.antigravityEnumRegistrationID = 0
	}
	if existing, exists := m.auths[auth.ID]; exists && existing != nil {
		auth.CredentialVersion = max(auth.CredentialVersion, existing.CredentialVersion) + 1
	} else if auth.CredentialVersion == 0 {
		auth.CredentialVersion = 1
	}
	auth.Generation = 1
	aliasTableBeforeSave := m.oauthModelAlias.Load()
	// Serialize this credential, but release the manager lock during store I/O.
	// Persist failures stay non-fatal, but must not be silent: a restart would
	// lose the credential that only exists in memory.
	_, adoptedCooldown, errPersist := m.persistLockedWithAdoption(ctx, auth)
	if errPersist != nil {
		if errors.Is(errPersist, ErrCodexAuthKindConflict) {
			if m.authEpochs[auth.ID] == auth.RegistrationEpoch {
				if hadPrevAuthEpoch {
					m.authEpochs[auth.ID] = prevAuthEpoch
				} else {
					delete(m.authEpochs, auth.ID)
				}
			}
			m.mu.Unlock()
			return nil, errPersist
		}
		log.WithFields(log.Fields{"auth_id": auth.ID, "credential": auth.ID, "provider": auth.Provider}).Warnf("failed to persist registered auth %s (%s): %v", auth.Provider, auth.ID, errPersist)
	}
	if m.authEpochs[auth.ID] != auth.RegistrationEpoch {
		m.mu.Unlock()
		return nil, fmt.Errorf("auth %s changed registration during persistence", auth.ID)
	}
	if adoptedCooldown {
		cooldownStateChanged = true
	}
	if m.oauthModelAlias.Load() != aliasTableBeforeSave {
		cooldownStateChanged = m.migrateAuthAliasModelStatesLocked(auth, nil, now, false) || cooldownStateChanged
		if len(auth.ModelStates) > 0 {
			updateAggregatedAvailability(auth, now)
		}
	}
	inheritedGroupCooldown := m.inheritAccountGroupCooldownsLocked(auth, now)
	if inheritedGroupCooldown {
		cooldownStateChanged = true
	}
	auth.ClearFileSnapshot()
	authClone := auth.Clone()
	m.auths[auth.ID] = authClone
	if m.removedAuthGroups != nil {
		delete(m.removedAuthGroups, auth.ID)
	}
	if m.deferredRefreshLog != nil {
		delete(m.deferredRefreshLog, auth.ID)
	}
	m.notifyAuthChangeLocked(auth.ID)
	// Snapshot before unlocking: MarkResult mutates the published auth in place.
	var schedulerSnapshot *Auth
	if m.scheduler != nil {
		schedulerSnapshot = authClone.Clone()
	}
	var projectionSnapshot *Auth
	if inheritedGroupCooldown {
		projectionSnapshot = authClone.Clone()
	}
	var groupSnapshot *Auth
	if AccountGroupKey(authClone) != "" {
		groupSnapshot = authClone.Clone()
	}
	m.mu.Unlock()
	releaseMutation()
	if !shouldDeferAPIKeyModelAliasRebuild(ctx) {
		m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	}
	if m.scheduler != nil {
		m.scheduler.upsertAuth(schedulerSnapshot)
	}
	if projectionSnapshot != nil {
		if !m.applyAuthRegistryProjections(projectionSnapshot, now) {
			m.scheduleAuthRegistryProjectionResync(projectionSnapshot)
		}
	}
	if groupSnapshot != nil {
		m.propagateAccountGroupActiveQuotas(ctx, groupSnapshot)
	}
	m.structuralEpoch.Add(1)
	m.queueRefreshReschedule(auth.ID)
	m.hook.OnAuthRegistered(ctx, auth.Clone())
	if cooldownStateChanged {
		m.persistCooldownStates(context.Background())
	}
	return auth.Clone(), nil
}

type updateAuthMode int

const (
	updateModeReplace updateAuthMode = iota
	updateModeRefresh
	updateModePrepare
)

// UpdatePreparedAuth atomically merges request preparation results into the latest runtime auth
// under the manager lock, preserving concurrent modifications without modifying refresh lifecycle fields.
func (m *Manager) UpdatePreparedAuth(ctx context.Context, base, updated *Auth) (*Auth, error) {
	return m.updateInternal(ctx, base, updated, updateModePrepare)
}

func (m *Manager) updatePreparedAuthStrict(ctx context.Context, base, updated *Auth) (*Auth, bool, bool, error) {
	return m.updateInternalWithStatus(ctx, base, updated, updateModePrepare, true)
}

// UpdateRefreshedAuth atomically merges refresh results into the latest runtime auth
// under the manager lock, preserving concurrent modifications (proxy_url, notes, weights, etc.).
func (m *Manager) UpdateRefreshedAuth(ctx context.Context, base, updated *Auth) (*Auth, error) {
	return m.updateInternal(ctx, base, updated, updateModeRefresh)
}

func (m *Manager) updateRefreshedAuthWithStatus(ctx context.Context, base, updated *Auth) (*Auth, bool, bool, error) {
	return m.updateInternalWithStatus(ctx, base, updated, updateModeRefresh, false)
}

// Update replaces an existing auth entry and notifies hooks.
func (m *Manager) Update(ctx context.Context, auth *Auth) (*Auth, error) {
	return m.updateInternal(ctx, nil, auth, updateModeReplace)
}

// Modify loads the latest auth for id while holding the per-auth mutation gate,
// applies edit to a clone of that auth, and commits the result through the
// standard persistence and publication path. It returns (nil, false, nil) if
// the auth is not present when the gate is acquired.
func (m *Manager) Modify(ctx context.Context, id string, expectedEpoch uint64, edit func(*Auth) error) (*Auth, bool, error) {
	id = strings.TrimSpace(id)
	if m == nil || id == "" || edit == nil {
		return nil, false, nil
	}
	releaseMutation, errMutation := m.lockAuthMutationContext(ctx, id)
	if errMutation != nil {
		return nil, false, errMutation
	}
	defer releaseMutation()

	m.mu.RLock()
	existing, ok := m.auths[id]
	var current *Auth
	var currentEpoch uint64
	if ok && existing != nil {
		current = existing.Clone()
		currentEpoch = existing.RegistrationEpoch
		if m.authEpochs != nil && m.authEpochs[id] > currentEpoch {
			currentEpoch = m.authEpochs[id]
		}
	}
	m.mu.RUnlock()
	if current == nil {
		return nil, false, nil
	}
	if expectedEpoch != 0 && expectedEpoch < currentEpoch {
		return nil, false, fmt.Errorf("update auth %s: stale registration epoch %d < %d", id, expectedEpoch, currentEpoch)
	}
	if errEdit := edit(current); errEdit != nil {
		return nil, false, errEdit
	}
	if expectedEpoch != 0 {
		current.RegistrationEpoch = expectedEpoch
	}
	committedAuth, didCommit, persistCooldown, errUpdate := m.updateInternalLocked(ctx, nil, current, updateModeReplace)
	releaseMutation()
	if errUpdate == nil && didCommit && committedAuth != nil {
		m.finishAuthUpdate(ctx, committedAuth, persistCooldown)
	}
	return committedAuth, errUpdate == nil && didCommit && committedAuth != nil, errUpdate
}

func (m *Manager) updateInternal(ctx context.Context, base, auth *Auth, mode updateAuthMode) (*Auth, error) {
	committedAuth, _, _, err := m.updateInternalWithStatus(ctx, base, auth, mode, false)
	return committedAuth, err
}

func (m *Manager) updateInternalWithStatus(ctx context.Context, base, auth *Auth, mode updateAuthMode, strictPrepareVersion bool) (*Auth, bool, bool, error) {
	if auth == nil || auth.ID == "" {
		return nil, false, false, nil
	}
	var onPersistDone func()
	ctx, onPersistDone = detachAutoRefreshPersistDone(ctx)
	releaseMutation, errMutation := m.lockAuthMutationContext(ctx, auth.ID)
	if errMutation != nil {
		return nil, false, false, errMutation
	}
	committedAuth, didCommit, baseSuperseded, persistCooldown, err := m.updateInternalLockedWithOptions(ctx, base, auth, mode, strictPrepareVersion)
	releaseMutation()
	if mode == updateModeRefresh && onPersistDone != nil {
		onPersistDone()
	}
	if err == nil && didCommit && committedAuth != nil {
		m.finishAuthUpdate(ctx, committedAuth, persistCooldown)
	}
	return committedAuth, didCommit, baseSuperseded, err
}

// finishAuthUpdate runs post-commit side effects after the per-auth mutation
// gate has been released, preserving the original update ordering in which
// hooks and scheduler updates could re-enter manager operations.
func (m *Manager) finishAuthUpdate(ctx context.Context, committed *Auth, persistCooldown bool) {
	if committed == nil {
		return
	}
	if !shouldDeferAPIKeyModelAliasRebuild(ctx) {
		m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	}
	if m.scheduler != nil {
		m.scheduler.upsertAuth(committed.Clone())
	}
	m.structuralEpoch.Add(1)
	m.queueRefreshReschedule(committed.ID)
	m.hook.OnAuthUpdated(ctx, committed.Clone())
	m.propagateAccountGroupActiveQuotas(ctx, committed)
	if persistCooldown {
		if AccountGroupKey(committed) != "" {
			if !m.applyAuthRegistryProjections(committed, time.Now()) {
				m.scheduleAuthRegistryProjectionResync(committed)
			}
		}
		m.persistCooldownStates(context.Background())
	}
}

// updateInternalLocked assumes the caller already holds the per-auth
// mutation lock. It only commits manager state; callers run
// finishAuthUpdate after releasing the gate. persistCooldownStates is also
// deferred by callers because it may re-enter manager operations.
// updateInternalLocked commits an update while the caller holds the gate.
// The second return value reports whether this call actually committed new
// state (versus returning the current snapshot for a discarded stale
// update); only real commits may run post-commit side effects.
func (m *Manager) updateInternalLocked(ctx context.Context, base, auth *Auth, mode updateAuthMode) (committedAuth *Auth, committed bool, persistCooldown bool, err error) {
	committedAuth, committed, _, persistCooldown, err = m.updateInternalLockedWithOptions(ctx, base, auth, mode, false)
	return committedAuth, committed, persistCooldown, err
}

func (m *Manager) updateInternalLockedWithOptions(ctx context.Context, base, auth *Auth, mode updateAuthMode, strictPrepareVersion bool) (committedAuth *Auth, committed bool, baseSuperseded bool, persistCooldown bool, err error) {
	if auth == nil || auth.ID == "" {
		return nil, false, false, false, nil
	}
	NormalizeCredentialMetadata(auth.Metadata)
	if errWeight := ValidateAuthWeight(auth); errWeight != nil {
		return nil, false, false, false, fmt.Errorf("update auth: %w", errWeight)
	}
	isFileSnapshot := mode == updateModeReplace && auth.HasFileSnapshot()
	if isFileSnapshot {
		m.mu.RLock()
		existing, ok := m.auths[auth.ID]
		m.mu.RUnlock()
		if !ok || existing == nil {
			return nil, false, false, false, nil
		}
		// Validate file snapshot freshness under the per-auth mutation gate
		// without holding m.mu across filesystem I/O.
		if !auth.FileSnapshotMatchesDisk() {
			m.mu.RLock()
			current := m.auths[auth.ID].Clone()
			m.mu.RUnlock()
			return current, false, false, false, nil
		}
	}
	m.mu.Lock()
	existing, ok := m.auths[auth.ID]
	if !ok || existing == nil {
		m.mu.Unlock()
		return nil, false, false, false, nil
	}
	if m.authEpochs == nil {
		m.authEpochs = make(map[string]uint64)
	}
	if existing.RegistrationEpoch > m.authEpochs[auth.ID] {
		m.authEpochs[auth.ID] = existing.RegistrationEpoch
	}
	if (mode == updateModeRefresh || mode == updateModePrepare) && base != nil && existing.RegistrationEpoch != base.RegistrationEpoch {
		m.mu.Unlock()
		return nil, false, true, false, fmt.Errorf("update auth %s: stale registration epoch %d != %d", auth.ID, base.RegistrationEpoch, existing.RegistrationEpoch)
	}
	baseSuperseded = base != nil && (existing.CredentialVersion != base.CredentialVersion || CredentialsChanged(base, existing))
	// Do not let an in-flight OAuth refresh or prepare overwrite a credential that no longer permits refresh.
	if mode == updateModeRefresh && authDisallowsRefresh(existing) {
		current := existing.Clone()
		m.mu.Unlock()
		return current, false, true, false, nil
	}
	if mode == updateModePrepare && authDisallowsRefresh(existing) && ((base != nil && !authDisallowsRefresh(base)) || !authDisallowsRefresh(auth)) {
		current := existing.Clone()
		m.mu.Unlock()
		return current, false, true, false, nil
	}
	// Do not let an in-flight refresh overwrite credentials committed after its snapshot.
	if mode == updateModeRefresh && baseSuperseded {
		if auth.CodexRefreshPatch == nil || !auth.CodexRefreshPatch.CanApplyTo(existing.Metadata) {
			current := existing.Clone()
			m.mu.Unlock()
			// Discarded stale refresh: committed=false so callers do not
			// run finishAuthUpdate for a state this call did not change.
			return current, false, true, false, nil
		}
	}
	if mode == updateModePrepare && strictPrepareVersion && baseSuperseded {
		current := existing.Clone()
		m.mu.Unlock()
		return current, false, true, false, nil
	}
	if mode == updateModeRefresh {
		merged := MergeRefreshedAuth(base, existing, auth)
		if merged != nil {
			if merged.Disabled || merged.Status == StatusDisabled {
				outerReplaced := outerCredentialsChanged(existing, merged)
				if !outerReplaced || (base != nil && auth.RefreshFailures != base.RefreshFailures) || (base == nil && auth.RefreshFailures != existing.RefreshFailures) {
					merged.RefreshFailures = auth.RefreshFailures
				}
			}
			auth = merged
			NormalizeCredentialMetadata(auth.Metadata)
		}
	} else if mode == updateModePrepare {
		merged := MergePreparedAuth(base, existing, auth)
		if merged != nil {
			auth = merged
			NormalizeCredentialMetadata(auth.Metadata)
		}
	}
	auth.localModelManager = nil
	if m.usesPublishedModelRoutes(auth) {
		auth.localModelManager = m
	}
	incomingFromExistingClone := !isFileSnapshot && existing.RegistrationEpoch > 0 && auth.RegistrationEpoch == existing.RegistrationEpoch
	if auth.RegistrationEpoch != 0 && auth.RegistrationEpoch < m.authEpochs[auth.ID] {
		m.mu.Unlock()
		return nil, false, true, false, fmt.Errorf("update auth %s: stale registration epoch %d < %d", auth.ID, auth.RegistrationEpoch, m.authEpochs[auth.ID])
	}
	if auth.RegistrationEpoch >= m.authEpochs[auth.ID] {
		m.authEpochs[auth.ID] = auth.RegistrationEpoch
	} else if auth.RegistrationEpoch == 0 {
		auth.RegistrationEpoch = m.authEpochs[auth.ID]
	}
	if !auth.indexAssigned && auth.Index == "" {
		auth.Index = existing.Index
		auth.indexAssigned = existing.indexAssigned
	}
	if isFileSnapshot && auth.CreatedAt.IsZero() {
		auth.CreatedAt = existing.CreatedAt
	}
	auth.Success = existing.Success
	auth.Failed = existing.Failed
	auth.recentRequests = existing.recentRequests
	auth.antigravityEnumRegistration = existing.antigravityEnumRegistration
	auth.antigravityEnumRegistrationID = existing.antigravityEnumRegistrationID
	if strings.EqualFold(auth.Provider, "antigravity") {
		if !strings.EqualFold(existing.Provider, "antigravity") || auth.antigravityEnumRegistrationID == 0 {
			auth.antigravityEnumRegistrationID = newAntigravityEnumRegistrationID()
		}
	} else {
		auth.antigravityEnumRegistrationID = 0
	}
	auth.antigravitySuppressionOwner = m.AntigravitySuppressionOwnerID()
	if existing.CopilotCatalog != nil || auth.CopilotCatalog != nil {
		// An unversioned file reload or stale clone cannot replace newer discovery.
		// A different account or upstream must discover its own permissions.
		switch {
		case existing.Provider != auth.Provider || auth.Disabled || auth.Status == StatusDisabled ||
			authMetadataString(existing, "base_url") != authMetadataString(auth, "base_url") ||
			authMetadataString(existing, "account_id") != authMetadataString(auth, "account_id") ||
			authRefreshToken(existing) != authRefreshToken(auth):
			auth.CopilotCatalog = copilot.UnavailableCatalog
		case auth.CopilotCatalog == nil || auth.Generation < existing.Generation || isFileSnapshot:
			auth.CopilotCatalog = existing.CopilotCatalog
		}
	}
	if auth.Generation <= existing.Generation {
		auth.Generation = existing.Generation + 1
	} else {
		auth.Generation++
	}
	existingVersion := existing.CredentialVersion
	if existingVersion == 0 {
		existingVersion = 1
	}
	credChanged := CredentialsChanged(existing, auth)
	if credChanged {
		auth.CredentialVersion = max(auth.CredentialVersion, existingVersion) + 1
	} else {
		auth.CredentialVersion = existingVersion
	}
	outerChanged := outerCredentialsChanged(existing, auth)
	if mode == updateModeReplace {
		if outerChanged && incomingFromExistingClone {
			var explicitRefreshKeys map[string]struct{}
			if intent := CodexFieldPatchIntentFromContext(ctx); intent != nil {
				explicitRefreshKeys = intent.ExplicitRefreshKeys
			}
			stripInheritedRefreshTimestampFields(existing, auth, explicitRefreshKeys)
		}
		auth.LastRefreshedAt = ReconcileLastRefreshedAt(existing, auth, outerChanged)
	}
	cooldownStateChanged := false
	now := time.Now()
	oldGroup := AccountGroupKey(existing)
	newGroup := AccountGroupKey(auth)
	accountGroupChanged := oldGroup != "" && newGroup != "" && oldGroup != newGroup
	if oldGroup != "" && oldGroup != newGroup {
		m.retainAuthAccountGroupQuotasLocked(existing, now)
	}
	if accountGroupChanged {
		if discardAccountGroupQuotaStateForIdentityChange(auth, now) || authHasAccountCooldownState(existing) {
			cooldownStateChanged = true
		}
	} else {
		preserveAuthRecoveryWatermarks(auth, existing)
	}
	if !existing.Disabled && existing.Status != StatusDisabled && !auth.Disabled && auth.Status != StatusDisabled {
		if !accountGroupChanged {
			if isFileSnapshot {
				auth.ModelStates = cloneModelStates(existing.ModelStates)
				if !credChanged {
					auth.NextRefreshAfter = existing.NextRefreshAfter
					auth.RefreshFailures = existing.RefreshFailures
				}
			} else if len(auth.ModelStates) == 0 && len(existing.ModelStates) > 0 {
				auth.ModelStates = cloneModelStates(existing.ModelStates)
			}
			if isFileSnapshot || (credChanged && mode == updateModeReplace && existing.Quota.Exceeded && existing.Quota.NextRecoverAt.After(now) && !auth.Quota.NextRecoverAt.After(now)) {
				if (auth.Status == "" || auth.Status == StatusActive) && existing.Status != "" {
					auth.Status = existing.Status
				}
				if auth.StatusMessage == "" {
					auth.StatusMessage = existing.StatusMessage
				}
				auth.Unavailable = existing.Unavailable
				auth.NextRetryAfter = existing.NextRetryAfter
				if auth.LastError == nil && existing.LastError != nil {
					auth.LastError = cloneError(existing.LastError)
				}
				copyCooldownFields(&auth.Quota, existing.Quota)
				auth.cooldownRecordedSeq = existing.cooldownRecordedSeq
				auth.quotaRecordedSeq = existing.quotaRecordedSeq
				auth.nonQuotaCooldownRecordedSeq = existing.nonQuotaCooldownRecordedSeq
				auth.QuotaObservedAt = laterTime(auth.QuotaObservedAt, existing.QuotaObservedAt)
				auth.forceCooldownUntil = existing.forceCooldownUntil
				auth.quotaForceCooldownUntil = existing.quotaForceCooldownUntil
				auth.credQuotaForceUntil = existing.credQuotaForceUntil
				auth.credentialRetryAfter = existing.credentialRetryAfter
				auth.authCredentialRebindUntil = existing.authCredentialRebindUntil
				auth.nonAuthCredentialRetryAfter = existing.nonAuthCredentialRetryAfter
				auth.nonAuthCredentialLastError = cloneError(existing.nonAuthCredentialLastError)
				auth.nonAuthCredentialRebindUntil = existing.nonAuthCredentialRebindUntil
				auth.nonQuotaCooldownUntil = existing.nonQuotaCooldownUntil
				auth.forceCooldownSeeded = existing.forceCooldownSeeded
			}
		}
		clearedAuthGrantRetry := false
		if credChanged || mode == updateModeRefresh {
			applyPreservedRejectedTokens(existing, auth, mode == updateModeRefresh)
			applyPreservedRenewalState(existing, auth, mode, now)
			if auth.RejectedAccessToken == "" || authAccessToken(auth) != auth.RejectedAccessToken {
				auth.RefreshFailures = 0
				if credChanged && mode != updateModeRefresh && auth.NextRefreshAfter.Equal(existing.NextRefreshAfter) {
					if authHasUnchangedRejectedRefreshToken(auth) {
						if exp, ok := auth.AccessTokenExpirationTime(); ok && !exp.IsZero() && exp.After(now) {
							auth.NextRefreshAfter = exp
						} else {
							auth.NextRefreshAfter = time.Time{}
						}
					} else {
						auth.NextRefreshAfter = time.Time{}
					}
				}
				canServeWithAccessToken := !auth.RequiresSignIn || auth.HasValidAccessToken(now)
				if canServeWithAccessToken {
					preserveNonAuth := mode == updateModeRefresh ||
						(credChanged && authRefreshToken(existing) != "" && authRefreshToken(existing) == authRefreshToken(auth))
					if reconcileAuthGrantCooldownAfterRefresh(auth, existing, preserveNonAuth, now) {
						clearedAuthGrantRetry = true
						cooldownStateChanged = true
						if seq := m.currentExecutionSeq(); seq > auth.availabilityRecoveredSeq {
							auth.availabilityRecoveredSeq = seq
						}
					} else if !auth.Quota.NextRecoverAt.After(now) && auth.Unavailable && !auth.NextRetryAfter.After(now) && !auth.credentialRetryAfter.After(now) && !effectiveAuthForceUntil(auth).After(now) {
						hadExpiredDeadline := !auth.Quota.NextRecoverAt.IsZero() || !auth.NextRetryAfter.IsZero() || !auth.credentialRetryAfter.IsZero() || !auth.forceCooldownUntil.IsZero()
						if hadExpiredDeadline {
							promoteExpiredAuthCooldownWatermarks(auth, now)
						}
						auth.Unavailable = false
						auth.NextRetryAfter = time.Time{}
						auth.cooldownRecordedSeq = 0
						auth.quotaRecordedSeq = 0
						auth.nonQuotaCooldownRecordedSeq = 0
						auth.forceCooldownUntil = time.Time{}
						auth.quotaForceCooldownUntil = time.Time{}
						auth.credentialRetryAfter = time.Time{}
						auth.authCredentialRebindUntil = time.Time{}
						auth.nonAuthCredentialRetryAfter = time.Time{}
						auth.nonAuthCredentialLastError = nil
						auth.nonAuthCredentialRebindUntil = time.Time{}
						auth.nonQuotaCooldownUntil = time.Time{}
						auth.LastError = nil
						auth.StatusMessage = ""
						auth.Status = StatusActive
						if !hadExpiredDeadline {
							if seq := m.currentExecutionSeq(); seq > auth.availabilityRecoveredSeq {
								auth.availabilityRecoveredSeq = seq
							}
						}
						cooldownStateChanged = true
					}
				}
				if canServeWithAccessToken {
					resumed := clearUnauthorizedModelStates(auth, now)
					if len(resumed) > 0 {
						cooldownStateChanged = true
						if seq := m.currentExecutionSeq(); seq > 0 {
							for _, model := range resumed {
								if state := auth.ModelStates[model]; state != nil && seq > state.availabilityRecoveredSeq {
									state.availabilityRecoveredSeq = seq
								}
							}
						}
					}
				} else if auth.RequiresSignIn && !auth.HasValidAccessToken(now) {
					auth.Unavailable = true
					auth.Status = StatusError
					if auth.StatusMessage == "" {
						if existing.StatusMessage != "" {
							auth.StatusMessage = existing.StatusMessage
						} else {
							auth.StatusMessage = "unauthorized (refresh token invalid)"
						}
					}
					if auth.LastError == nil {
						if existing.LastError != nil {
							auth.LastError = cloneError(existing.LastError)
						} else if auth.RefreshError != nil {
							auth.LastError = refreshAccessError(auth, auth.RefreshError.Message, false, hasUnauthorizedAuthFailure(existing))
							if auth.LastError.Code == "refresh_outcome_unknown" {
								auth.StatusMessage = auth.LastError.Message
							}
						}
					}
				}
			}
		} else {
			applyPreservedRejectedTokens(existing, auth, false)
			applyPreservedRenewalState(existing, auth, mode, now)
		}
		// A refresh that confirms quota restoration (issue #6690) releases the
		// credential-wide cooldown early; otherwise the active credential
		// quota below is preserved exactly as before.
		devinQuotaRestored := mode == updateModeRefresh && ApplyDevinQuotaRestoration(auth, existing, now)
		if devinQuotaRestored {
			cooldownStateChanged = true
			if restoreSeq := m.currentExecutionSeq(); restoreSeq > 0 {
				if existing.Quota.Exceeded && existing.Quota.Reason == "credential_quota" && existing.Quota.NextRecoverAt.After(now) {
					if restoreSeq > auth.quotaResetSeq {
						auth.quotaResetSeq = restoreSeq
					}
				} else {
					for model, state := range auth.ModelStates {
						if state == nil {
							continue
						}
						if existingState := existing.ModelStates[model]; existingState != nil && existingState.Quota.Exceeded && !state.Quota.Exceeded && restoreSeq > state.quotaResetSeq {
							state.quotaResetSeq = restoreSeq
						}
					}
				}
			}
		} else if !accountGroupChanged && existing.Quota.Exceeded && existing.Quota.Reason == "credential_quota" && existing.Quota.NextRecoverAt.After(now) {
			auth.Unavailable = existing.Unavailable
			if clearedAuthGrantRetry {
				auth.NextRetryAfter = existing.Quota.NextRecoverAt
				if existing.forceCooldownUntil.After(auth.NextRetryAfter) {
					auth.NextRetryAfter = existing.forceCooldownUntil
				}
				if auth.credentialRetryAfter.After(auth.NextRetryAfter) {
					auth.NextRetryAfter = auth.credentialRetryAfter
				}
			} else {
				auth.NextRetryAfter = existing.NextRetryAfter
				if auth.credentialRetryAfter.After(auth.NextRetryAfter) {
					auth.NextRetryAfter = auth.credentialRetryAfter
				}
			}
			// Preserve cooldown fields without overwriting passive observation snapshots.
			copyCooldownFields(&auth.Quota, existing.Quota)
			auth.cooldownRecordedSeq = existing.cooldownRecordedSeq
			auth.quotaRecordedSeq = existing.quotaRecordedSeq
			auth.QuotaObservedAt = laterTime(auth.QuotaObservedAt, existing.QuotaObservedAt)
			auth.forceCooldownUntil = existing.forceCooldownUntil
			auth.quotaForceCooldownUntil = existing.quotaForceCooldownUntil
			auth.credQuotaForceUntil = existing.credQuotaForceUntil
			if !clearedAuthGrantRetry {
				auth.credentialRetryAfter = existing.credentialRetryAfter
				auth.authCredentialRebindUntil = existing.authCredentialRebindUntil
				auth.nonAuthCredentialRetryAfter = existing.nonAuthCredentialRetryAfter
				auth.nonAuthCredentialLastError = cloneError(existing.nonAuthCredentialLastError)
				auth.nonAuthCredentialRebindUntil = existing.nonAuthCredentialRebindUntil
				auth.nonQuotaCooldownUntil = existing.nonQuotaCooldownUntil
				auth.nonQuotaCooldownRecordedSeq = existing.nonQuotaCooldownRecordedSeq
			}
			auth.forceCooldownSeeded = existing.forceCooldownSeeded
			if auth.Status == StatusActive {
				auth.Status = existing.Status
			}
		} else if !accountGroupChanged && !credChanged && mode == updateModeReplace && existing.forceCooldownUntil.After(now) && !auth.NextRetryAfter.After(now) {
			auth.Unavailable = existing.Unavailable
			auth.NextRetryAfter = existing.NextRetryAfter
			auth.cooldownRecordedSeq = existing.cooldownRecordedSeq
			auth.quotaRecordedSeq = existing.quotaRecordedSeq
			auth.nonQuotaCooldownRecordedSeq = existing.nonQuotaCooldownRecordedSeq
			auth.QuotaObservedAt = laterTime(auth.QuotaObservedAt, existing.QuotaObservedAt)
			auth.forceCooldownUntil = existing.forceCooldownUntil
			auth.quotaForceCooldownUntil = existing.quotaForceCooldownUntil
			auth.credQuotaForceUntil = existing.credQuotaForceUntil
			auth.credentialRetryAfter = existing.credentialRetryAfter
			auth.authCredentialRebindUntil = existing.authCredentialRebindUntil
			auth.nonAuthCredentialRetryAfter = existing.nonAuthCredentialRetryAfter
			auth.nonAuthCredentialLastError = cloneError(existing.nonAuthCredentialLastError)
			auth.nonAuthCredentialRebindUntil = existing.nonAuthCredentialRebindUntil
			auth.nonQuotaCooldownUntil = existing.nonQuotaCooldownUntil
			auth.forceCooldownSeeded = existing.forceCooldownSeeded
			if auth.LastError == nil && existing.LastError != nil {
				auth.LastError = cloneError(existing.LastError)
			}
			if auth.StatusMessage == "" {
				auth.StatusMessage = existing.StatusMessage
			}
			if auth.Status == StatusActive {
				auth.Status = existing.Status
			}
		}
		if isFileSnapshot && reconcileOrphanedAuthUnavailable(auth, now) {
			cooldownStateChanged = true
		}
	} else {
		applyPreservedRejectedTokens(existing, auth, mode == updateModeRefresh)
		applyPreservedRenewalState(existing, auth, mode, now)
		// Refresh updates must retain their outcome rather than the pending job marker.
		if mode != updateModeRefresh {
			if !credChanged {
				auth.NextRefreshAfter = existing.NextRefreshAfter
				auth.RefreshFailures = existing.RefreshFailures
			} else if auth.RejectedAccessToken == "" || authAccessToken(auth) != auth.RejectedAccessToken {
				auth.RefreshFailures = 0
				if auth.NextRefreshAfter.Equal(existing.NextRefreshAfter) {
					if authHasUnchangedRejectedRefreshToken(auth) {
						if exp, ok := auth.AccessTokenExpirationTime(); ok && !exp.IsZero() && exp.After(now) {
							auth.NextRefreshAfter = exp
						} else {
							auth.NextRefreshAfter = time.Time{}
						}
					} else {
						auth.NextRefreshAfter = time.Time{}
					}
				}
			} else if authHasUnchangedRejectedRefreshToken(auth) {
				if exp, ok := auth.AccessTokenExpirationTime(); ok && !exp.IsZero() && exp.After(now) {
					auth.NextRefreshAfter = exp
				} else {
					auth.NextRefreshAfter = time.Time{}
				}
			}
		}
		if (existing.Disabled || existing.Status == StatusDisabled) && !auth.Disabled && auth.Status != StatusDisabled {
			if reconcileReenabledAuthState(auth, existing, now) {
				cooldownStateChanged = true
			}
			if reenableSeq := m.currentExecutionSeq(); reenableSeq > 0 {
				if !auth.Unavailable && auth.Status != StatusError && reenableSeq > auth.availabilityRecoveredSeq {
					auth.availabilityRecoveredSeq = reenableSeq
				}
				for model, state := range auth.ModelStates {
					if state == nil || state.Status == StatusDisabled || state.Unavailable {
						continue
					}
					if existingState := existing.ModelStates[model]; existingState != nil && existingState.Status == StatusDisabled && reenableSeq > state.availabilityRecoveredSeq {
						state.availabilityRecoveredSeq = reenableSeq
					}
				}
			}
		}
	}
	if sameQuotaObservationAccount(existing, auth) {
		observation := mergeQuotaObservation(existing.Quota.Clone(), auth.Quota)
		if !observation.ObservedAt.IsZero() {
			auth.Quota.ObservedAt = observation.ObservedAt
			auth.Quota.Signals = observation.Signals
		}
	}
	if !accountGroupChanged {
		preserveAuthRecoveryWatermarks(auth, existing)
	}
	auth.UpdatedAt = now
	cooldownStateChanged = m.migrateAuthAliasModelStatesLocked(auth, nil, now, false) || cooldownStateChanged
	seedInitialForceCooldownDeadlines(auth)
	if oldGroup != "" && (auth.Disabled || auth.Status == StatusDisabled || m.cooldownDisabledForAuth(auth) || hasNewlyDisabledModelState(existing, auth)) {
		m.retainAuthAccountGroupQuotasLocked(existing, now)
	}
	if auth.Disabled || auth.Status == StatusDisabled {
		cooldownStateChanged = clearCooldownStateForAuth(auth, now) || cooldownStateChanged
	} else if m.cooldownDisabledForAuth(auth) {
		if clearDisabledCooldownStateForAuth(auth, now) {
			cooldownStateChanged = true
			if seq := m.currentExecutionSeq(); seq > auth.availabilityRecoveredSeq {
				auth.availabilityRecoveredSeq = seq
			}
		}
	} else if m.devinModelLevelCoolingEnabled() {
		cooldownStateChanged = RescopeDevinCredentialQuotaForModelCooling(auth, now) || cooldownStateChanged
	}
	if existing.Metadata != nil && AntigravityAuthGrantFingerprint(existing) == AntigravityAuthGrantFingerprint(auth) {
		if persistedHints, hasHints := existing.Metadata["antigravity_capability_hints"]; hasHints {
			if auth.Metadata == nil {
				auth.Metadata = make(map[string]any)
			}
			auth.Metadata["antigravity_capability_hints"] = persistedHints
		}
	}
	auth.EnsureIndex()
	// Save before publication, including the transactional Meta mint path.
	// Runtime-only changes made during I/O are merged below, never overwritten.
	existingBeforeSave := existing.Clone()
	refreshPatchBeforeSave := auth.CodexRefreshPatch
	persistMetaMint := (mode == updateModePrepare || mode == updateModeRefresh) && strings.EqualFold(strings.TrimSpace(auth.Provider), "meta")
	persistCtx := ctx
	if mode != updateModeRefresh && !outerChanged {
		persistCtx = WithCodexDiskOuterProtection(ctx)
	}
	adopted, adoptedCooldown, errPersist := m.persistLockedWithAdoption(persistCtx, auth)
	if errPersist != nil {
		// A minted Meta key must reach the store before requests can use it.
		if persistMetaMint {
			m.mu.Unlock()
			return nil, false, baseSuperseded, false, fmt.Errorf("persist meta auth: %w", errPersist)
		}
		// A disk auth_kind or transition baseline conflict must abort the commit so
		// runtime state is not diverged from the newer credential on disk.
		if errors.Is(errPersist, ErrCodexAuthKindConflict) {
			m.mu.Unlock()
			return nil, false, baseSuperseded, false, errPersist
		}
		// Ordinary persistence failures remain non-fatal, but never silent.
		log.WithFields(log.Fields{"auth_id": auth.ID, "credential": auth.ID, "provider": auth.Provider}).Warnf("failed to persist updated auth %s (%s): %v", auth.Provider, auth.ID, errPersist)
	}
	if m.authEpochs[auth.ID] != auth.RegistrationEpoch {
		m.mu.Unlock()
		return nil, false, true, false, fmt.Errorf("auth %s changed registration during persistence", auth.ID)
	}
	if adoptedCooldown {
		cooldownStateChanged = true
	}
	oldGroupBeforeSave := AccountGroupKey(existingBeforeSave)
	newGroupAfterSave := AccountGroupKey(auth)
	groupChangedAfterSave := oldGroupBeforeSave != "" && newGroupAfterSave != "" && oldGroupBeforeSave != newGroupAfterSave
	if oldGroupBeforeSave != "" && oldGroupBeforeSave != newGroupAfterSave {
		m.retainAuthAccountGroupQuotasLocked(existing, now)
	}
	if !groupChangedAfterSave {
		mergeAuthSaveDelta(auth, existingBeforeSave, existing, false)
	}
	if adopted {
		if base != nil && (mode == updateModeRefresh || mode == updateModePrepare) {
			baseSuperseded = true
		}
		if existing.CredentialVersion >= auth.CredentialVersion {
			auth.CredentialVersion = existing.CredentialVersion + 1
		}
		prior := mergeAdoptedGrantPrior(existing, auth)
		if m.reconcileAdoptedAuthGrantStateLocked(prior, auth, time.Now()) {
			cooldownStateChanged = true
		}
	}
	if groupChangedAfterSave && adopted {
		if discardAccountGroupQuotaStateForIdentityChange(auth, now) || authHasAccountCooldownState(existingBeforeSave) {
			cooldownStateChanged = true
		}
	}
	if m.migrateAuthAliasModelStatesLocked(auth, nil, now, false) {
		cooldownStateChanged = true
		updateAggregatedAvailability(auth, now)
	}
	if !adopted && ((auth.RejectedAccessToken == "" && existing.RejectedAccessToken != "") || (auth.RejectedSIWCAccessToken == "" && existing.RejectedSIWCAccessToken != "")) {
		probe := auth.Clone()
		probe.CodexRefreshPatch = refreshPatchBeforeSave
		applyPreservedRejectedTokens(existing, probe, mode == updateModeRefresh)
		auth.RejectedAccessToken = probe.RejectedAccessToken
		auth.RejectedSIWCAccessToken = probe.RejectedSIWCAccessToken
	}
	if !adopted && (existing.RequiresSignIn != existingBeforeSave.RequiresSignIn ||
		!equalErrorPtr(existing.RefreshError, existingBeforeSave.RefreshError) ||
		existing.RejectedRefreshToken != existingBeforeSave.RejectedRefreshToken ||
		existing.RejectedSIWCRefreshToken != existingBeforeSave.RejectedSIWCRefreshToken ||
		existing.RenewalWarnedRefreshToken != existingBeforeSave.RenewalWarnedRefreshToken ||
		!existing.RenewalEventAt.Equal(existingBeforeSave.RenewalEventAt) ||
		existing.InferenceVerified != existingBeforeSave.InferenceVerified ||
		!existing.LastInferenceVerifiedAt.Equal(existingBeforeSave.LastInferenceVerifiedAt) ||
		existing.RenewalVerified != existingBeforeSave.RenewalVerified ||
		!existing.LastRenewalVerifiedAt.Equal(existingBeforeSave.LastRenewalVerifiedAt)) {
		probe := auth.Clone()
		probe.CodexRefreshPatch = refreshPatchBeforeSave
		applyPreservedRenewalState(existing, probe, mode, now)
		auth.RequiresSignIn = probe.RequiresSignIn
		auth.RefreshError = probe.RefreshError
		auth.RejectedRefreshToken = probe.RejectedRefreshToken
		auth.RejectedSIWCRefreshToken = probe.RejectedSIWCRefreshToken
		auth.RenewalWarnedRefreshToken = probe.RenewalWarnedRefreshToken
		auth.RenewalEventAt = probe.RenewalEventAt
		auth.AdoptedAt = probe.AdoptedAt
		auth.AdoptedGrantHash = probe.AdoptedGrantHash
		auth.InferenceVerified = probe.InferenceVerified
		auth.LastInferenceVerifiedAt = probe.LastInferenceVerifiedAt
		auth.RenewalVerified = probe.RenewalVerified
		auth.LastRenewalVerifiedAt = probe.LastRenewalVerifiedAt
		if authHasUnchangedRejectedRefreshToken(auth) && !existingBeforeSave.RequiresSignIn {
			if exp, okExp := auth.AccessTokenExpirationTime(); okExp && !exp.IsZero() && exp.After(now) {
				if auth.NextRefreshAfter.IsZero() || auth.NextRefreshAfter.Before(exp) {
					auth.NextRefreshAfter = exp
				}
			}
		}
	}
	if (existingBeforeSave.Disabled || existingBeforeSave.Status == StatusDisabled) && !auth.Disabled && auth.Status != StatusDisabled {
		if reconcileReenabledAuthState(auth, existing, now) {
			cooldownStateChanged = true
		}
	} else if isFileSnapshot && !auth.Disabled && auth.Status != StatusDisabled {
		if reconcileOrphanedAuthUnavailable(auth, now) {
			cooldownStateChanged = true
		}
	}
	modelReenabled := hasReenabledModelState(existingBeforeSave, auth) || hasReenabledModelState(existing, auth)
	if !auth.Disabled && auth.Status != StatusDisabled && modelReenabled {
		if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
			if hasUnwrappedActiveCredentialModelState(auth, now) {
				propagateCredentialQuotaToModelStatesLocked(auth, nil, auth.Quota.NextRecoverAt, auth.Quota.BackoffLevel, auth.Quota.cooldownSignals, true, auth.Quota.NextRecoverAt, now)
				wrapSeq := authQuotaWatermarkSeq(auth)
				for _, state := range auth.ModelStates {
					if state == nil || state.Status == StatusDisabled {
						continue
					}
					if wrapSeq > state.cooldownRecordedSeq {
						state.cooldownRecordedSeq = wrapSeq
					}
					if wrapSeq > state.credentialQuotaWrapSeq {
						state.credentialQuotaWrapSeq = wrapSeq
					}
				}
				updateAggregatedAvailability(auth, now)
				cooldownStateChanged = true
			}
		} else if releaseStaleCredentialWrapsOnReenabledModels(existingBeforeSave, existing, auth, now) {
			updateAggregatedAvailability(auth, now)
			cooldownStateChanged = true
		}
	}
	if !auth.Disabled && auth.Status != StatusDisabled && AccountGroupKey(auth) != "" &&
		(AccountGroupKey(auth) != AccountGroupKey(existingBeforeSave) ||
			existingBeforeSave.Disabled ||
			existingBeforeSave.Status == StatusDisabled ||
			hasUnauthorizedAuthFailure(existingBeforeSave) ||
			modelReenabled ||
			(m.cooldownDisabledForAuth(existingBeforeSave) && !m.cooldownDisabledForAuth(auth))) {
		if m.inheritAccountGroupCooldownsLocked(auth, now) {
			cooldownStateChanged = true
		}
	}
	if existing.Generation >= auth.Generation {
		auth.Generation = existing.Generation + 1
	}
	auth.ClearFileSnapshot()
	authClone := auth.Clone()
	m.auths[auth.ID] = authClone
	if m.removedAuthGroups != nil {
		delete(m.removedAuthGroups, auth.ID)
	}
	if m.deferredRefreshLog != nil && (existingBeforeSave == nil || existingBeforeSave.RegistrationEpoch != authClone.RegistrationEpoch || existingBeforeSave.CredentialVersion != authClone.CredentialVersion) {
		delete(m.deferredRefreshLog, auth.ID)
	}
	m.notifyAuthChangeLocked(auth.ID)
	// Snapshot before unlocking: MarkResult mutates the published auth in place.
	var schedulerSnapshot *Auth
	if m.scheduler != nil {
		schedulerSnapshot = authClone.Clone()
	}
	shouldForgetWeighted := authClone.Disabled ||
		authClone.Status == StatusDisabled ||
		(authWeight(existingBeforeSave) > 0 && authWeight(authClone) <= 0) ||
		executorKeyFromAuth(existingBeforeSave) != executorKeyFromAuth(authClone)
	forgetEpoch := authClone.RegistrationEpoch
	forgetGen := authClone.Generation
	m.mu.Unlock()
	_ = schedulerSnapshot
	if shouldForgetWeighted {
		m.forgetWeightedAuthUpTo(authClone.ID, forgetEpoch, forgetGen)
	}
	return auth.Clone(), true, baseSuperseded, cooldownStateChanged, nil
}

// reconcileReenabledAuthState reconciles availability and status when a
// credential transitions from disabled back to enabled. It clears disabled-era
// unavailability and disabled model states while keeping unresolved sign-in or
// rejected-token failures explicitly marked as StatusError.
func reconcileReenabledAuthState(auth, existing *Auth, now time.Time) bool {
	if auth == nil || auth.Disabled || auth.Status == StatusDisabled {
		return false
	}
	changed := clearTOSViolationMetadata(auth)
	if clearClaudeAccountOnHoldMetadata(auth) {
		changed = true
	}
	if isClaudeAccountOnHoldResultError(auth.RefreshError) {
		auth.RefreshError = nil
		changed = true
	}
	for _, state := range auth.ModelStates {
		if state == nil || state.Status != StatusDisabled {
			continue
		}
		resetModelState(state, now)
		changed = true
	}
	requiresSignInBlocked := auth.RequiresSignIn && !auth.HasValidAccessToken(now)
	rejectedAccessBlocked := hasRejectedActiveAccessToken(auth)
	if requiresSignInBlocked || rejectedAccessBlocked || hasUnauthorizedAuthFailure(auth) {
		auth.Unavailable = true
		auth.Status = StatusError
		if auth.StatusMessage == "" || strings.HasPrefix(strings.ToLower(strings.TrimSpace(auth.StatusMessage)), "disabled") {
			if existing != nil && existing.StatusMessage != "" && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(existing.StatusMessage)), "disabled") {
				auth.StatusMessage = existing.StatusMessage
			} else {
				auth.StatusMessage = "unauthorized (refresh token invalid)"
			}
		}
		if auth.RefreshError != nil && auth.RefreshError.Code == "refresh_outcome_unknown" {
			// Use refreshAccessError so a diagnostic 401 from an unknown SIWC refresh
			// does not escalate into a terminal unauthorized block for valid outer tokens.
			auth.LastError = refreshAccessError(auth, auth.RefreshError.Message, rejectedAccessBlocked, hasUnauthorizedAuthFailure(existing))
			if auth.LastError != nil && auth.LastError.Code == "refresh_outcome_unknown" {
				auth.StatusMessage = auth.LastError.Message
			}
		} else if auth.LastError == nil {
			if auth.RefreshError != nil {
				auth.LastError = refreshAccessError(auth, auth.RefreshError.Message, rejectedAccessBlocked, hasUnauthorizedAuthFailure(existing))
			} else if existing != nil && existing.LastError != nil && !isTOSViolationResultError(existing.LastError) {
				auth.LastError = cloneError(existing.LastError)
			}
		}
		return true
	}
	prevUnavailable := auth.Unavailable
	if len(auth.ModelStates) > 0 {
		updateAggregatedAvailability(auth, now)
	} else if auth.Unavailable &&
		!auth.NextRetryAfter.After(now) &&
		!(auth.Quota.Exceeded && auth.Quota.NextRecoverAt.After(now)) &&
		!auth.credentialRetryAfter.After(now) &&
		!effectiveAuthForceUntil(auth).After(now) {
		auth.Unavailable = false
		auth.NextRetryAfter = time.Time{}
		applyCooldownFields(&auth.Quota, QuotaState{})
	}
	if auth.Unavailable != prevUnavailable {
		changed = true
	}
	if !auth.Unavailable && !hasModelError(auth, now) && !effectiveAuthForceUntil(auth).After(now) {
		auth.Status = StatusActive
		auth.StatusMessage = ""
		auth.LastError = nil
	}
	return changed
}

func hasRejectedActiveAccessToken(auth *Auth) bool {
	if auth == nil {
		return false
	}
	if IsCodexUseSIWC(auth) {
		token := authSIWCTokenField(auth, "access_token")
		return (auth.RejectedSIWCAccessToken != "" && token == auth.RejectedSIWCAccessToken) ||
			(auth.RejectedAccessToken != "" && token == auth.RejectedAccessToken)
	}
	token := authOuterAccessToken(auth)
	return auth.RejectedAccessToken != "" && token == auth.RejectedAccessToken
}

// IsOrphanedAuthUnavailable reports whether auth carries an unexplained
// auth-level Unavailable=true flag with StatusActive, empty error details,
// no quota exhaustion, no retry/cooldown deadline, no model errors, and no
// unresolved sign-in or token-rejection block.
func IsOrphanedAuthUnavailable(auth *Auth, now time.Time) bool {
	return isOrphanedAuthUnavailable(auth, now)
}

func isOrphanedAuthUnavailable(auth *Auth, now time.Time) bool {
	if auth == nil || !auth.Unavailable || auth.Disabled || auth.Status == StatusDisabled {
		return false
	}
	if auth.Status != StatusActive {
		return false
	}
	if strings.TrimSpace(auth.StatusMessage) != "" || auth.LastError != nil {
		return false
	}
	if auth.Quota.Exceeded || !auth.Quota.NextRecoverAt.IsZero() || !auth.NextRetryAfter.IsZero() {
		return false
	}
	if auth.credentialRetryAfter.After(now) || effectiveAuthForceUntil(auth).After(now) {
		return false
	}
	if exp, ok := auth.AccessTokenExpirationTime(); ok && !exp.IsZero() && !exp.After(now) {
		return false
	}
	if hasUnauthorizedAuthFailure(auth) || (auth.RequiresSignIn && !auth.HasValidAccessToken(now)) {
		return false
	}
	if hasRejectedActiveAccessToken(auth) {
		return false
	}
	if hasModelError(auth, now) {
		return false
	}
	return true
}

// reconcileOrphanedAuthUnavailable clears a stale auth.Unavailable flag carried
// across file-snapshot reloads when an enabled credential has StatusActive, no
// active cooldown deadline, no model errors, and no unresolved auth/token block.
func reconcileOrphanedAuthUnavailable(auth *Auth, now time.Time) bool {
	if !isOrphanedAuthUnavailable(auth, now) {
		return false
	}
	if len(auth.ModelStates) > 0 {
		updateAggregatedAvailability(auth, now)
		return !auth.Unavailable
	}
	auth.Unavailable = false
	auth.NextRetryAfter = time.Time{}
	applyCooldownFields(&auth.Quota, QuotaState{})
	return true
}

func equalErrorPtr(a, b *Error) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Code == b.Code && a.Message == b.Message && a.Retryable == b.Retryable && a.HTTPStatus == b.HTTPStatus
}

// Remove deletes an auth from runtime state without persisting.
// Disk and token-store deletion must be handled by the caller.
func (m *Manager) Remove(ctx context.Context, id string) {
	m.RemoveIf(ctx, id, nil)
}

// RemoveIf deletes an auth from runtime state while holding the per-auth
// mutation gate when predicate is nil or returns true for the current auth.
func (m *Manager) RemoveIf(ctx context.Context, id string, predicate func(*Auth) bool) bool {
	if m == nil {
		return false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	releaseMutation := m.lockAuthMutation(id)
	defer releaseMutation()

	if predicate != nil {
		m.mu.RLock()
		snapshot := m.auths[id]
		if snapshot != nil {
			snapshot = snapshot.Clone()
		}
		m.mu.RUnlock()
		if !predicate(snapshot) {
			return false
		}
	}

	m.mu.Lock()
	existing := m.auths[id]
	if existing == nil {
		m.mu.Unlock()
		return false
	}
	provider := strings.TrimSpace(existing.Provider)
	removedEpoch := existing.RegistrationEpoch
	if group := accountGroupKey(existing); group != "" {
		if m.removedAuthGroups == nil {
			m.removedAuthGroups = make(map[string]string)
		}
		m.removedAuthGroups[id] = group
		m.captureRemovedAuthAccountGroupQuotasLocked(existing, time.Now())
	} else if m.removedAuthGroups != nil {
		delete(m.removedAuthGroups, id)
	}
	delete(m.auths, id)
	m.notifyAuthChangeLocked(id)
	if m.modelPoolOffsets != nil {
		delete(m.modelPoolOffsets, id)
	}
	if m.deferredRefreshLog != nil {
		delete(m.deferredRefreshLog, id)
	}
	for sessionID, sessionAuths := range m.homeRuntimeAuths {
		if sessionAuths == nil {
			continue
		}
		delete(sessionAuths, id)
		if len(sessionAuths) == 0 {
			delete(m.homeRuntimeAuths, sessionID)
		}
	}
	for sessionID, owners := range m.homeRuntimeAuthOwners {
		delete(owners, id)
		if len(owners) == 0 {
			delete(m.homeRuntimeAuthOwners, sessionID)
		}
	}
	if m.authEpochs == nil {
		m.authEpochs = make(map[string]uint64)
	}
	if existing.RegistrationEpoch > m.authEpochs[id] {
		m.authEpochs[id] = existing.RegistrationEpoch
	}
	m.authEpochs[id]++
	tombstoneEpoch := m.authEpochs[id]
	if strings.EqualFold(provider, "antigravity") {
		clearAntigravityAICodeMetadataSuppressedForManagerEpoch(m.AntigravitySuppressionOwnerID(), id, removedEpoch)
	}
	m.mu.Unlock()
	if strings.EqualFold(provider, "antigravity") {
		EvictAntigravityCreditsHint(id)
		evictLocalAntigravityModelEnums(existing)
	}
	m.forgetWeightedAuthUpTo(id, tombstoneEpoch, ^uint64(0))
	releaseMutation()

	if !shouldDeferAPIKeyModelAliasRebuild(ctx) {
		m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	}
	if m.scheduler != nil {
		m.scheduler.RecordRemovalTombstone(id, tombstoneEpoch)
	}
	m.structuralEpoch.Add(1)
	m.queueRefreshUnschedule(id)
	m.invalidateSessionAffinity(id)

	if provider != "" {
		if exec, ok := m.Executor(provider); ok && exec != nil {
			if authCloser, okAuthCloser := exec.(AuthExecutionSessionCloser); okAuthCloser && authCloser != nil {
				authCloser.CloseAuthExecutionSessions(id)
			} else if closer, okCloser := exec.(ExecutionSessionCloser); okCloser {
				closer.CloseExecutionSession(CloseAllExecutionSessionsID)
			}
		}
	}
	m.persistCooldownStates(context.Background())
	return true
}

func (m *Manager) invalidateSessionAffinity(authID string) {
	if m == nil || authID == "" {
		return
	}
	sel := m.Selector()
	if invalidator, ok := sel.(interface{ InvalidateAuth(string) }); ok && invalidator != nil {
		invalidator.InvalidateAuth(authID)
		m.releasePluginSessionBindingsForAuth(authID)
	}
}

func (m *Manager) forgetWeightedAuthUpTo(authID string, maxEpoch, maxGen uint64) {
	if m == nil || authID == "" {
		return
	}
	sel := m.Selector()
	if epochForgetter, ok := sel.(interface {
		ForgetAuthUpTo(string, uint64, uint64)
	}); ok && epochForgetter != nil {
		epochForgetter.ForgetAuthUpTo(authID, maxEpoch, maxGen)
		return
	}
	if forgetter, ok := sel.(interface{ ForgetAuth(string) }); ok && forgetter != nil {
		forgetter.ForgetAuth(authID)
	}
}

// Load resets manager state from the backing store.
func (m *Manager) Load(ctx context.Context) error {
	// Exclude complete Save/publication transactions, including new registrations
	// not yet present in auths. Never wait for this barrier while holding m.mu.
	lockCtx := ctx
	if lockCtx == nil {
		lockCtx = context.Background()
	}
	if errAcquire := m.authLoadGate.Acquire(lockCtx, math.MaxInt64); errAcquire != nil {
		return errAcquire
	}
	defer m.authLoadGate.Release(math.MaxInt64)
	m.mu.RLock()
	store := m.store
	m.mu.RUnlock()
	if store == nil {
		return nil
	}
	items, err := store.List(ctx)
	if err != nil {
		return err
	}
	// A reload can also reintroduce an ID previously removed from this
	// manager. Invalidate those registrations, not an ordinary warm startup.
	var reintroduced []antigravityEnumInvalidation
	m.mu.RLock()
	for _, auth := range items {
		if auth != nil && m.authEpochs[auth.ID] != 0 && m.auths[auth.ID] == nil && strings.EqualFold(auth.Provider, "antigravity") {
			reintroduced = append(reintroduced, antigravityEnumInvalidation{auth: auth, maxEpoch: m.authEpochs[auth.ID]})
		}
	}
	m.mu.RUnlock()
	if errInvalidate := invalidateLocalAntigravityModelEnums(lockCtx, m.AntigravitySuppressionOwnerID(), reintroduced...); errInvalidate != nil {
		return fmt.Errorf("load auths: invalidate model enums: %w", errInvalidate)
	}
	m.mu.Lock()
	now := time.Now()
	previousAuths := m.auths
	m.auths = make(map[string]*Auth, len(items))
	m.deferredRefreshLog = nil
	if m.authEpochs == nil {
		m.authEpochs = make(map[string]uint64, len(items))
	}
	for _, auth := range items {
		if auth == nil || auth.ID == "" {
			continue
		}
		NormalizeCredentialMetadata(auth.Metadata)
		if errWeight := ValidateAuthWeight(auth); errWeight != nil {
			continue
		}
		auth.EnsureIndex()
		auth.localModelManager = nil
		if m.usesPublishedModelRoutes(auth) {
			auth.localModelManager = m
		}
		_ = m.migrateAuthAliasModelStatesLocked(auth, nil, now, false)
		seedInitialForceCooldownDeadlines(auth)
		if len(auth.ModelStates) > 0 {
			updateAggregatedAvailability(auth, now)
		}
		auth.CopilotCatalog = nil
		knownRegistration := m.authEpochs[auth.ID] != 0
		m.authEpochs[auth.ID] = max(m.authEpochs[auth.ID], auth.RegistrationEpoch) + 1
		auth.RegistrationEpoch = m.authEpochs[auth.ID]
		auth.antigravitySuppressionOwner = m.AntigravitySuppressionOwnerID()
		auth.Generation = 1
		if prev, exists := previousAuths[auth.ID]; exists && prev != nil {
			auth.antigravityEnumRegistration = prev.antigravityEnumRegistration
			auth.CredentialVersion = max(auth.CredentialVersion, prev.CredentialVersion)
			if CredentialsChanged(prev, auth) {
				auth.CredentialVersion++
			}
			if strings.EqualFold(auth.Provider, "antigravity") {
				if strings.EqualFold(prev.Provider, "antigravity") && prev.antigravityEnumRegistrationID != 0 {
					auth.antigravityEnumRegistrationID = prev.antigravityEnumRegistrationID
				} else {
					auth.antigravityEnumRegistrationID = newAntigravityEnumRegistrationID()
				}
				carryForwardAntigravityAICodeMetadataSuppression(m.AntigravitySuppressionOwnerID(), auth.ID, prev.RegistrationEpoch, auth.RegistrationEpoch)
			} else {
				auth.antigravityEnumRegistrationID = 0
				if strings.EqualFold(prev.Provider, "antigravity") {
					clearAntigravityAICodeMetadataSuppressedForManagerEpoch(m.AntigravitySuppressionOwnerID(), auth.ID, prev.RegistrationEpoch)
				}
			}
		} else if strings.EqualFold(auth.Provider, "antigravity") {
			if knownRegistration {
				auth.antigravityEnumRegistration = newAntigravityEnumRegistration()
			}
			auth.antigravityEnumRegistrationID = newAntigravityEnumRegistrationID()
		} else {
			auth.antigravityEnumRegistrationID = 0
		}
		if auth.CredentialVersion == 0 {
			auth.CredentialVersion = 1
		}
		m.auths[auth.ID] = auth.Clone()
		if m.removedAuthGroups != nil {
			delete(m.removedAuthGroups, auth.ID)
		}
	}
	for prevID, prevAuth := range previousAuths {
		if _, exists := m.auths[prevID]; !exists {
			m.captureRemovedAuthAccountGroupQuotasLocked(prevAuth, now)
		}
	}
	_ = m.reconcileAccountGroupCooldownsLocked(now)

	type removalTombstone struct {
		id    string
		epoch uint64
	}
	var removedTombstones []removalTombstone
	for prevID, prevAuth := range previousAuths {
		if _, exists := m.auths[prevID]; !exists {
			if group := accountGroupKey(prevAuth); group != "" {
				if m.removedAuthGroups == nil {
					m.removedAuthGroups = make(map[string]string)
				}
				m.removedAuthGroups[prevID] = group
			} else if m.removedAuthGroups != nil {
				delete(m.removedAuthGroups, prevID)
			}
			m.authEpochs[prevID]++
			removedTombstones = append(removedTombstones, removalTombstone{
				id:    prevID,
				epoch: m.authEpochs[prevID],
			})
			if prevAuth != nil && strings.EqualFold(prevAuth.Provider, "antigravity") {
				clearAntigravityAICodeMetadataSuppressedForManagerEpoch(m.AntigravitySuppressionOwnerID(), prevID, prevAuth.RegistrationEpoch)
			}
		}
	}

	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil {
		cfg = &internalconfig.Config{}
	}
	m.rebuildAPIKeyModelAliasLocked(cfg)
	for id := range m.authChangeWatchers {
		m.notifyAuthChangeLocked(id)
	}
	m.mu.Unlock()

	if m.scheduler != nil {
		for _, rt := range removedTombstones {
			m.scheduler.RecordRemovalTombstone(rt.id, rt.epoch)
		}
	}
	for _, rt := range removedTombstones {
		m.forgetWeightedAuthUpTo(rt.id, rt.epoch, ^uint64(0))
	}
	m.structuralEpoch.Add(1)
	m.syncScheduler()
	return nil
}

type authPersistLock struct {
	mu             sync.Mutex
	lastEpoch      uint64
	lastGeneration uint64
}

func (m *Manager) persist(ctx context.Context, auth *Auth) error {
	m.mu.RLock()
	store := m.store
	m.mu.RUnlock()
	if store == nil || auth == nil {
		return nil
	}
	if errWeight := ValidateAuthWeight(auth); errWeight != nil {
		return fmt.Errorf("persist auth: %w", errWeight)
	}
	if IsConfigAPIKeyAuth(auth) {
		return nil
	}
	if auth.Attributes != nil {
		if v := strings.ToLower(strings.TrimSpace(auth.Attributes["runtime_only"])); v == "true" {
			return nil
		}
	}
	if IsPluginVirtualAuth(auth) {
		return nil
	}
	// Skip persistence when metadata is absent (e.g., runtime-only auths).
	if auth.Metadata == nil {
		return nil
	}

	lockVal, _ := m.persistLocks.LoadOrStore(auth.ID, &authPersistLock{})
	pLock, _ := lockVal.(*authPersistLock)
	if pLock != nil {
		pLock.mu.Lock()
		defer pLock.mu.Unlock()
		if auth.RegistrationEpoch < pLock.lastEpoch || (auth.RegistrationEpoch == pLock.lastEpoch && auth.Generation < pLock.lastGeneration) {
			return nil
		}
		prevPersistEpoch := pLock.lastEpoch
		prevPersistGen := pLock.lastGeneration
		pLock.lastEpoch = auth.RegistrationEpoch
		pLock.lastGeneration = auth.Generation
		if shouldSkipPersist(ctx) {
			return nil
		}
		releaseFg, errWait := m.beginForegroundStoreSave(ctx)
		if errWait != nil {
			pLock.lastEpoch = prevPersistEpoch
			pLock.lastGeneration = prevPersistGen
			return errWait
		}
		defer releaseFg()
		_, err := store.Save(ctx, auth)
		if errors.Is(err, ErrCodexAuthKindConflict) {
			pLock.lastEpoch = prevPersistEpoch
			pLock.lastGeneration = prevPersistGen
		}
		return err
	}

	if shouldSkipPersist(ctx) {
		return nil
	}
	releaseFg, errWait := m.beginForegroundStoreSave(ctx)
	if errWait != nil {
		return errWait
	}
	defer releaseFg()
	_, err := store.Save(ctx, auth)
	return err
}

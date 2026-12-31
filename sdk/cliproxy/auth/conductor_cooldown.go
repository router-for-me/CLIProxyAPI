package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/gorilla/websocket"
	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	internalutil "github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var quotaCooldownDisabled atomic.Bool

var recordWindowsUpstreamSuccess = baseauth.RecordWindowsUpstreamSuccess

func isRemoteUpstreamAuth(auth *Auth) bool {
	if auth == nil {
		return false
	}
	baseURL := ""
	if auth.Attributes != nil {
		baseURL = strings.TrimSpace(auth.Attributes["base_url"])
	}
	if baseURL == "" {
		baseURL = strings.TrimSpace(authMetadataString(auth, "base_url"))
	}
	if baseURL == "" {
		return true
	}
	raw := baseURL
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	parsed, errParse := url.Parse(raw)
	if errParse != nil {
		return false
	}
	host := strings.TrimRight(strings.ToLower(strings.TrimSpace(parsed.Hostname())), ".")
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsPrivate()) {
		return false
	}
	return true
}

func recordRemoteUpstreamSuccess(ctx context.Context, auth *Auth, provider string, startedAt, completedAt time.Time) {
	if startedAt.IsZero() || !cliproxyexecutor.UpstreamAttempted(ctx) || !isRemoteUpstreamAuth(auth) {
		return
	}
	effectiveProvider := strings.TrimSpace(provider)
	if auth != nil && strings.TrimSpace(auth.Provider) != "" {
		effectiveProvider = strings.TrimSpace(auth.Provider)
	}
	if effectiveProvider == "" {
		return
	}
	if completedAt.IsZero() {
		completedAt = time.Now()
	}
	if startedAt.After(completedAt) {
		return
	}
	if recordFn := recordWindowsUpstreamSuccess; recordFn != nil {
		recordFn(effectiveProvider, startedAt, completedAt)
	}
}

var transientErrorCooldownSeconds atomic.Int64

// SetQuotaCooldownDisabled toggles auth/model cooldown scheduling globally.
func SetQuotaCooldownDisabled(disable bool) {
	quotaCooldownDisabled.Store(disable)
}

// SetTransientErrorCooldownSeconds configures cooldowns for 408/500/502/503/504.
// 0 keeps the legacy default; negative values disable transient error cooldowns.
func SetTransientErrorCooldownSeconds(seconds int) {
	transientErrorCooldownSeconds.Store(int64(seconds))
}

// QuotaCooldownDisabledForAuth returns whether cooling is disabled for the auth under global settings.
func QuotaCooldownDisabledForAuth(auth *Auth) bool {
	return quotaCooldownDisabledForAuth(auth)
}

// QuotaCooldownDisabledForAuthWithConfig returns whether cooling is disabled for the auth with the given config.
func QuotaCooldownDisabledForAuthWithConfig(auth *Auth, cfg *internalconfig.Config) bool {
	return quotaCooldownDisabledForAuthWithConfig(auth, cfg)
}

func quotaCooldownDisabledForAuth(auth *Auth) bool {
	return quotaCooldownDisabledForAuthWithConfig(auth, nil)
}

func quotaCooldownDisabledForAuthWithConfig(auth *Auth, cfg *internalconfig.Config) bool {
	// Home owns cooldown state, so downstream instances must not schedule local cooldowns.
	if cfg != nil && cfg.Home.Enabled {
		return true
	}
	if auth != nil {
		if override, ok := auth.DisableCoolingOverride(); ok {
			return override
		}
		if override, ok := providerCoolingOverrideForAuth(auth, cfg); ok {
			return override
		}
	}
	if cfg != nil && cfg.DisableCooling {
		return true
	}
	return quotaCooldownDisabled.Load()
}

func providerCoolingOverrideForAuth(auth *Auth, cfg *internalconfig.Config) (bool, bool) {
	if auth == nil || cfg == nil {
		return false, false
	}
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	if provider == "" {
		return false, false
	}
	providerKey := ""
	compatName := ""
	if auth.Attributes != nil {
		providerKey = strings.TrimSpace(auth.Attributes["provider_key"])
		compatName = strings.TrimSpace(auth.Attributes["compat_name"])
	}
	if providerKey == "" && compatName == "" && provider != "openai-compatibility" {
		return false, false
	}
	if providerKey == "" {
		providerKey = provider
	}
	entry := resolveNamedCompatibility(cfg.OpenAICompatibility, providerKey, compatName, provider)
	if entry == nil || entry.DisableCooling == nil {
		return false, false
	}
	return *entry.DisableCooling, true
}

func nextTransientErrorRetryAfter(now time.Time) time.Time {
	return recoverableFailureRetryAfterWithHint(now, nil, false)
}

func recoverableFailureRetryAfter(now time.Time, disableCooling bool) time.Time {
	return recoverableFailureRetryAfterWithHint(now, nil, disableCooling)
}

// transientRateLimitRetryAfter resolves the model-scoped cooldown for a
// transient capacity 429. An explicit zero retry hint means the upstream
// accepts an immediate retry and suppresses the default transient cooldown;
// only a missing hint falls back to that default.
func transientRateLimitRetryAfter(now time.Time, retryAfter *time.Duration, disableCooling bool) time.Time {
	return transientRateLimitRetryAfterWithPolicy(now, retryAfter, disableCooling, int(transientErrorCooldownSeconds.Load()))
}
func transientRateLimitRetryAfterWithPolicy(now time.Time, retryAfter *time.Duration, disableCooling bool, seconds int) time.Time {
	if retryAfter != nil && *retryAfter == 0 {
		return time.Time{}
	}
	return transientRetryDeadline(now, retryAfter, disableCooling, seconds)
}

func recoverableFailureRetryAfterWithHint(now time.Time, retryAfter *time.Duration, disableCooling bool) time.Time {
	return transientRetryDeadline(now, retryAfter, disableCooling, int(transientErrorCooldownSeconds.Load()))
}
func transientRetryDeadline(now time.Time, retryAfter *time.Duration, disableCooling bool, seconds int) time.Time {
	if disableCooling {
		return time.Time{}
	}
	if seconds < 0 {
		return time.Time{}
	}
	if retryAfter != nil && *retryAfter > 0 {
		return now.Add(*retryAfter)
	}
	if seconds == 0 {
		return now.Add(transientErrorCooldown)
	}
	return now.Add(time.Duration(seconds) * time.Second)
}

// SetConfig updates the runtime config snapshot used by request-time helpers.
// Callers should provide the latest config on reload so per-credential alias mapping stays in sync.
func (m *Manager) SetConfig(cfg *internalconfig.Config) {
	if m == nil {
		return
	}
	m.configCooldownMu.Lock()
	defer m.configCooldownMu.Unlock()
	if m.setConfigSnapshotLocked(cfg) {
		m.persistCooldownStatesLocked(context.Background())
	}
}

// SetConfigSnapshot updates only in-memory configuration state. It reports whether
// a caller must persist cleared cooldown state after its commit critical section.
func (m *Manager) SetConfigSnapshot(cfg *internalconfig.Config) bool {
	if m == nil {
		return false
	}
	m.configCooldownMu.Lock()
	defer m.configCooldownMu.Unlock()
	return m.setConfigSnapshotLocked(cfg)
}

func (m *Manager) setConfigSnapshotLocked(cfg *internalconfig.Config) bool {
	if cfg == nil {
		cfg = &internalconfig.Config{}
	} else {
		cfg = cfg.CloneForRuntime()
	}
	m.mu.RLock()
	oldCooldownStore := m.cooldownStore
	m.mu.RUnlock()
	previousCfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if homeSessionAliasTTL(previousCfg) != homeSessionAliasTTL(cfg) {
		m.homeSessionAliases.clear()
	}
	m.runtimeConfig.Store(cfg)
	if skipAntigravityTOSRefreshEnabled(previousCfg) != skipAntigravityTOSRefreshEnabled(cfg) || RefreshPolicyForConfig(previousCfg) != RefreshPolicyForConfig(cfg) {
		m.rescheduleAntigravityRefreshLoop()
	}
	clearedCooldowns := m.clearDisabledCooldownStates(cfg)
	if clearedCooldowns && oldCooldownStore != nil {
		m.mu.Lock()
		if m.cooldownStore == oldCooldownStore {
			m.pendingCooldownStateStore = oldCooldownStore
		}
		m.mu.Unlock()
	}
	if !cfg.Home.Enabled {
		m.clearHomeRuntimeAuths()
	}
	m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	return clearedCooldowns
}

// ApplyConfigWithCooldownStateStore serializes a config update with its cooldown
// store transition. It persists the resulting state to the captured old store before
// exposing the resolved replacement store.
func (m *Manager) ApplyConfigWithCooldownStateStore(ctx context.Context, cfg *internalconfig.Config, store CooldownStateStore) bool {
	if m == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}

	m.configCooldownMu.Lock()
	defer m.configCooldownMu.Unlock()
	m.mu.RLock()
	oldStore := m.cooldownStore
	m.mu.RUnlock()
	m.setConfigSnapshotLocked(cfg)
	if oldStore != nil && !m.persistCooldownStatesToLocked(ctx, oldStore) {
		return false
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cooldownStore != oldStore {
		return false
	}
	if m.pendingCooldownStateStore == oldStore {
		m.pendingCooldownStateStore = nil
	}
	m.cooldownStore = store
	return true
}

// PersistCooldownStates writes the current cooldown snapshot using ctx.
func (m *Manager) PersistCooldownStates(ctx context.Context) {
	m.persistCooldownStates(ctx)
}

// SwapCooldownStateStore persists cleared state to the old store before replacing it.
// Persistence is deliberately performed without holding the manager lock.
func (m *Manager) SwapCooldownStateStore(ctx context.Context, store CooldownStateStore, persistOld bool) bool {
	if m == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	m.configCooldownMu.Lock()
	defer m.configCooldownMu.Unlock()
	m.mu.RLock()
	oldStore := m.cooldownStore
	pendingStore := m.pendingCooldownStateStore
	m.mu.RUnlock()
	storeToPersist := pendingStore
	if storeToPersist == nil && persistOld {
		storeToPersist = oldStore
	}
	if storeToPersist != nil && !m.persistCooldownStatesToLocked(ctx, storeToPersist) {
		return false
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cooldownStore != oldStore {
		return false
	}
	if m.pendingCooldownStateStore == storeToPersist {
		m.pendingCooldownStateStore = nil
	}
	m.cooldownStore = store
	return true
}

func (m *Manager) cooldownDisabledForAuth(auth *Auth) bool {
	if m == nil {
		return quotaCooldownDisabledForAuth(auth)
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	return quotaCooldownDisabledForAuthWithConfig(auth, cfg)
}

func (m *Manager) devinModelLevelCoolingEnabled() bool {
	if m == nil {
		return false
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	return cfg != nil && cfg.Devin.ModelLevelCooling
}

const maxAuthRegistryProjectionRetries = 10

func (m *Manager) applyAuthRegistryProjections(snapshot *Auth, now time.Time) bool {
	if m == nil || snapshot == nil || strings.TrimSpace(snapshot.ID) == "" {
		return true
	}
	reg := registry.GetGlobalRegistry()
	for retry := 0; retry < maxAuthRegistryProjectionRetries; retry++ {
		// Hold m.mu.RLock across registration validation and registry commit so
		// same-ID credential replacement (which mutates m.authEpochs/m.auths
		// under m.mu.Lock) cannot interleave between the epoch check and
		// ApplyClientModelProjections. Lock order is strictly m.mu -> reg.mutex.
		m.mu.RLock()
		current := m.auths[snapshot.ID]
		sameRegistration := current != nil &&
			current.RegistrationEpoch == snapshot.RegistrationEpoch &&
			(m.authEpochs == nil || m.authEpochs[snapshot.ID] == snapshot.RegistrationEpoch)
		if !sameRegistration {
			m.mu.RUnlock()
			return true
		}
		if current.Generation > snapshot.Generation {
			snapshot = current.Clone()
			now = time.Now()
		}
		supportedModels, regEpoch := reg.GetModelsAndEpochForClient(snapshot.ID)
		if len(supportedModels) == 0 {
			m.mu.RUnlock()
			return true
		}
		projections := make([]registry.ClientModelProjection, 0, len(supportedModels))
		for _, sm := range supportedModels {
			if sm == nil || strings.TrimSpace(sm.ID) == "" {
				continue
			}
			projections = append(projections, m.clientModelProjectionForAuth(snapshot, sm.ID, now))
		}
		if len(projections) == 0 {
			m.mu.RUnlock()
			return true
		}
		if m.beforeApplyRegistryProjectionsHook != nil {
			m.beforeApplyRegistryProjectionsHook(snapshot.ID, regEpoch, retry)
		}
		applied := reg.ApplyClientModelProjections(snapshot.ID, regEpoch, snapshot.Generation, projections)
		m.mu.RUnlock()
		if applied {
			return true
		}
		// If the catalog epoch is unchanged, ApplyClientModelProjections rejected
		// a stale generation (a newer projection already won); do not retry.
		if reg.ClientRegistrationEpoch(snapshot.ID) == regEpoch {
			return true
		}
	}
	return false
}

func (m *Manager) scheduleAuthRegistryProjectionResync(snapshot *Auth) {
	if m == nil || snapshot == nil || strings.TrimSpace(snapshot.ID) == "" {
		return
	}
	go func(target *Auth) {
		for {
			runtime.Gosched()
			if m.applyAuthRegistryProjections(target, time.Now()) {
				return
			}
		}
	}(snapshot)
}

// HasDevinCredentialQuota reports an active account quota that can be
// reconsidered when model-level cooling is enabled. Forced layers are
// checked after restoring the full cooldown snapshot.
func HasDevinCredentialQuota(auth *Auth, now time.Time) bool {
	return auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "devin") &&
		!auth.Disabled && auth.Status != StatusDisabled && !hasUnauthorizedAuthFailure(auth) &&
		auth.Quota.Exceeded && strings.TrimSpace(auth.Quota.Reason) == "credential_quota" && auth.Quota.NextRecoverAt.After(now)
}

// RescopeDevinCredentialQuotaForModelCooling converts an active Devin
// credential-wide quota cooldown into model-scoped cooldowns when
// devin.model-level-cooling is enabled (issue #8682). Models whose own error
// reported Devin daily/weekly quota exhaustion retain their model-level
// cooldown; propagated sibling blocks reinstate any live independent shadow or
// release immediately so unmetered models are not stuck behind a stale wrap.
func RescopeDevinCredentialQuotaForModelCooling(auth *Auth, now time.Time) bool {
	if !HasDevinCredentialQuota(auth, now) {
		return false
	}
	seedInitialForceCooldownDeadlines(auth)
	if effectiveCredQuotaForceUntil(auth).After(now) {
		return false
	}
	existing := auth.Clone()
	applyCooldownFields(&auth.Quota, QuotaState{})
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		reason := strings.TrimSpace(state.Quota.Reason)
		if state.Quota.Exceeded && (reason == "quota" || reason == "credential_quota") && state.Quota.NextRecoverAt.After(now) &&
			isDevinQuotaExhaustionMessage(devinStateErrorText(state)) {
			state.Quota.Reason = "quota"
			state.credentialQuotaPropagated = false
			if state.credentialQuotaShadow != nil && !isModelStateActiveCooldown(state.credentialQuotaShadow, now) {
				state.credentialQuotaShadow = nil
			}
			state.UpdatedAt = now
			continue
		}
		if !state.credentialQuotaPropagated && reason != "credential_quota" {
			continue
		}
		if shadow := state.credentialQuotaShadow; shadow != nil && isModelStateActiveCooldown(shadow, now) {
			preservedSeq := shadow.cooldownRecordedSeq
			prevState := state.cloneShallow()
			*state = *shadow.cloneShallow()
			state.cooldownRecordedSeq = preservedSeq
			preserveModelStateRecoveryWatermarks(state, prevState)
			state.credentialQuotaPropagated = false
			state.credentialQuotaShadow = nil
			state.UpdatedAt = now
			continue
		}
		resetModelState(state, now)
	}
	independentForce := effectiveAuthForceUntil(existing)
	auth.credQuotaForceUntil = time.Time{}
	auth.forceCooldownSeeded = true
	if independentForce.After(now) {
		auth.forceCooldownUntil = independentForce
		auth.Unavailable = true
		auth.NextRetryAfter = independentForce
		auth.Status = StatusError
		if isForceCooldownError(existing.LastError) {
			auth.LastError = cloneError(existing.LastError)
			auth.StatusMessage = existing.StatusMessage
		} else {
			auth.LastError = nil
			auth.StatusMessage = ErrorCodeForceCooldown
		}
	} else {
		auth.forceCooldownUntil = time.Time{}
		auth.Status = StatusActive
		auth.StatusMessage = ""
		auth.LastError = nil
		auth.Unavailable = false
		auth.NextRetryAfter = time.Time{}
	}
	if len(auth.ModelStates) > 0 {
		updateAggregatedAvailability(auth, now)
		if auth.Unavailable && auth.Status == StatusActive {
			auth.Status = StatusError
		}
	} else if auth.credentialRetryAfter.After(now) {
		auth.Unavailable = true
		if auth.NextRetryAfter.Before(auth.credentialRetryAfter) {
			auth.NextRetryAfter = auth.credentialRetryAfter
		}
		auth.Status = StatusError
	}
	auth.Generation++
	auth.UpdatedAt = now
	return true
}

func (m *Manager) clearDisabledCooldownStates(cfg *internalconfig.Config) bool {
	if m == nil {
		return false
	}
	now := time.Now()
	snapshots := make([]*Auth, 0)
	snapshotIdx := make(map[string]int)
	m.mu.Lock()
	for _, auth := range m.auths {
		if auth == nil {
			continue
		}
		isDisabled := auth.Disabled || auth.Status == StatusDisabled
		var cleared bool
		if isDisabled {
			cleared = clearCooldownStateForAuth(auth, now)
		} else if quotaCooldownDisabledForAuthWithConfig(auth, cfg) {
			cleared = clearDisabledCooldownStateForAuth(auth, now)
			if cleared {
				seq := m.currentExecutionSeq()
				if seq > auth.availabilityRecoveredSeq {
					auth.availabilityRecoveredSeq = seq
				}
			}
		} else if cfg != nil && cfg.Devin.ModelLevelCooling {
			cleared = RescopeDevinCredentialQuotaForModelCooling(auth, now)
		}
		if cleared {
			snapshotIdx[auth.ID] = len(snapshots)
			snapshots = append(snapshots, auth.Clone())
		}
	}
	for _, reconciled := range m.reconcileAccountGroupCooldownsWithConfigLocked(cfg, now) {
		reconciled.Generation++
		reconciled.UpdatedAt = now
		if idx, ok := snapshotIdx[reconciled.ID]; ok {
			snapshots[idx] = reconciled.Clone()
		} else {
			snapshotIdx[reconciled.ID] = len(snapshots)
			snapshots = append(snapshots, reconciled.Clone())
		}
	}
	m.mu.Unlock()

	if m.scheduler != nil {
		for _, snapshot := range snapshots {
			m.scheduler.upsertAuth(snapshot)
		}
	}
	for _, snapshot := range snapshots {
		if !m.applyAuthRegistryProjections(snapshot, now) {
			m.scheduleAuthRegistryProjectionResync(snapshot)
		}
	}
	return len(snapshots) > 0
}

// RestoreCooldownStates restores unexpired persisted cooldown records into registered auths.
func (m *Manager) RestoreCooldownStates(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	type restoreAuthBaseline struct {
		credentialVersion uint64
		registrationEpoch uint64
		lastRefreshedAt   time.Time
	}
	m.mu.RLock()
	store := m.cooldownStore
	preLoadBaselines := make(map[string]restoreAuthBaseline, len(m.auths))
	for id, auth := range m.auths {
		if auth == nil {
			continue
		}
		preLoadBaselines[id] = restoreAuthBaseline{
			credentialVersion: auth.CredentialVersion,
			registrationEpoch: auth.RegistrationEpoch,
			lastRefreshedAt:   auth.EffectiveLastRefreshedAt(),
		}
	}
	m.mu.RUnlock()
	if store == nil {
		return nil
	}
	records, errLoad := store.Load(ctx)
	if errLoad != nil {
		return errLoad
	}
	if len(records) == 0 {
		return nil
	}

	now := time.Now()
	authLevelRecords := make([]CooldownStateRecord, 0)
	snapshotsByID := make(map[string]*Auth)

	m.mu.Lock()
	authRefreshedOrReplacedDuringLoad := func(authID string) bool {
		auth := m.auths[authID]
		if auth == nil {
			return false
		}
		base, existed := preLoadBaselines[authID]
		if !existed {
			return false
		}
		return auth.CredentialVersion != base.credentialVersion ||
			auth.RegistrationEpoch != base.registrationEpoch ||
			!auth.EffectiveLastRefreshedAt().Equal(base.lastRefreshedAt)
	}
	for _, record := range records {
		if strings.TrimSpace(record.Model) == "" {
			authLevelRecords = append(authLevelRecords, record)
			continue
		}
		authID := strings.TrimSpace(record.AuthID)
		if m.restoreCooldownRecordWithOptionsLocked(record, now, authRefreshedOrReplacedDuringLoad(authID)) {
			if auth := m.auths[authID]; auth != nil {
				snapshotsByID[auth.ID] = auth.Clone()
			}
		}
	}
	// Resolve legacy account-force provenance while the original model keys,
	// deadlines, and failure origins are still available for aggregate detection.
	for i := range authLevelRecords {
		record := &authLevelRecords[i]
		auth := m.auths[strings.TrimSpace(record.AuthID)]
		if record.ForceCooldownEvaluated || auth == nil {
			continue
		}
		authForce := recordAuthLevelForceUntil(*record)
		if isLegacyAggregatedAuthRecord(*record, auth.ModelStates, now) {
			authForce = time.Time{}
		}
		record.ForceCooldownUntil = authForce
		record.CredQuotaForceCooldownUntil = recordCredQuotaForceUntil(*record)
		record.ForceCooldownEvaluated = true
	}
	// Join equivalent stored model rows before restoring account layers or publishing
	// scheduler snapshots. Catalog evidence preserves independent route aliases.
	for authID := range snapshotsByID {
		auth := m.auths[authID]
		if m.usesPublishedModelRoutes(auth) {
			models := registry.GetGlobalRegistry().GetModelsForClient(authID)
			if len(models) > 0 {
				changed := m.discardSupersededRestoredModelCooldowns(auth, models, now)
				changed = m.migrateAuthAliasModelStatesLocked(auth, models, now, false) || changed
				if changed {
					reconcileAggregatedAuthState(auth, now)
					snapshotsByID[authID] = auth.Clone()
				}
			}
		}
	}
	for _, record := range authLevelRecords {
		authID := strings.TrimSpace(record.AuthID)
		if m.restoreCooldownRecordWithOptionsLocked(record, now, authRefreshedOrReplacedDuringLoad(authID)) {
			if auth := m.auths[authID]; auth != nil {
				snapshotsByID[auth.ID] = auth.Clone()
			}
		}
	}
	for authID := range snapshotsByID {
		if auth := m.auths[authID]; auth != nil {
			if m.cooldownDisabledForAuth(auth) {
				if clearDisabledCooldownStateForAuth(auth, now) {
					seq := m.currentExecutionSeq()
					if seq > auth.availabilityRecoveredSeq {
						auth.availabilityRecoveredSeq = seq
					}
					snapshotsByID[authID] = auth.Clone()
				}
			} else if m.devinModelLevelCoolingEnabled() {
				if RescopeDevinCredentialQuotaForModelCooling(auth, now) {
					snapshotsByID[authID] = auth.Clone()
				}
			}
		}
	}
	for _, reconciled := range m.reconcileAccountGroupCooldownsLocked(now) {
		reconciled.Generation++
		snapshotsByID[reconciled.ID] = reconciled.Clone()
	}
	m.mu.Unlock()

	if m.scheduler != nil {
		for _, snapshot := range snapshotsByID {
			m.scheduler.upsertAuth(snapshot)
		}
	}
	var projectionErrs []error
	for _, snapshot := range snapshotsByID {
		if !m.applyAuthRegistryProjections(snapshot, now) {
			projectionErrs = append(projectionErrs, fmt.Errorf("apply registry projections for auth %s: catalog epoch changed across %d attempts", snapshot.ID, maxAuthRegistryProjectionRetries))
		}
	}
	m.persistCooldownStates(context.Background())
	if len(projectionErrs) > 0 {
		return errors.Join(projectionErrs...)
	}
	return nil
}

// discardSupersededRestoredModelCooldowns applies the live target's observation
// fences before the legacy migration merge preserves overlapping deadlines.
func (m *Manager) discardSupersededRestoredModelCooldowns(auth *Auth, models []*registry.ModelInfo, now time.Time) bool {
	targets, routes := m.buildAliasMigrationMapsLocked(auth, models, false)
	changed := false
	for key, state := range auth.ModelStates {
		lookup := modelStateLookupKey(auth, key)
		if state == nil || targets[lookup] != "" || routes[lookup] == "" {
			continue
		}
		target := auth.ModelStates[StoredCredentialModelKey(auth.ModelStates, routes[lookup])]
		if target == nil || target == state {
			continue
		}
		own := state
		if state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota" {
			own = state.credentialQuotaShadow
		}
		if own == nil {
			continue
		}
		targetOwn := target
		if target.credentialQuotaPropagated || target.Quota.Reason == "credential_quota" {
			targetOwn = target.credentialQuotaShadow
		}
		// A healthy model has no shadow when an account cooldown covers its success.
		success := targetOwn == nil && target.LastError == nil
		if targetOwn != nil {
			success = targetOwn.Status == StatusActive && !targetOwn.Unavailable && !targetOwn.Quota.Exceeded && targetOwn.LastError == nil
		}
		successAt := target.UpdatedAt
		if targetOwn != nil {
			successAt = targetOwn.UpdatedAt
		}
		if success && !successAt.IsZero() && successAt.After(target.QuotaResetAt) && !own.UpdatedAt.After(successAt) {
			// A later success supersedes all older model failures, not account wraps.
			if own == state {
				target.QuotaResetAt = laterTime(target.QuotaResetAt, state.QuotaResetAt)
				delete(auth.ModelStates, key)
			} else {
				state.credentialQuotaShadow = nil
				state.NextRetryAfter = state.Quota.NextRecoverAt
			}
			changed = true
		} else if !target.QuotaResetAt.IsZero() && !own.UpdatedAt.After(target.QuotaResetAt) && stripModelQuota(own, now) {
			// A quota reset must retain independent non-quota and force provenance.
			if own != state {
				state.NextRetryAfter = laterTime(state.Quota.NextRecoverAt, own.NextRetryAfter)
			}
			changed = true
		}
	}
	return changed
}

func (m *Manager) restoreCooldownRecordLocked(record CooldownStateRecord, now time.Time) bool {
	return m.restoreCooldownRecordWithOptionsLocked(record, now, false)
}

func (m *Manager) restoreCooldownRecordWithOptionsLocked(record CooldownStateRecord, now time.Time, refreshedOrReplaced bool) bool {
	auth := m.auths[strings.TrimSpace(record.AuthID)]
	return restoreCredentialCooldown(auth, record, now, refreshedOrReplaced, m.cooldownDisabledForAuth(auth), false)
}

func isAntigravityCooldownProvider(auth *Auth, record CooldownStateRecord) bool {
	if key := executorKeyFromAuth(auth); key != "" {
		return key == "antigravity"
	}
	return strings.EqualFold(strings.TrimSpace(record.Provider), "antigravity")
}

func isAntigravityTransientNotFoundResultError(err *Error) bool {
	if err == nil || isModelSupportResultError(err) || isForceCooldownError(err) {
		return false
	}
	status := statusCodeFromResult(err)
	if status != http.StatusNotFound {
		return false
	}
	return antigravity.IsAntigravityTransientNotFoundError(status, []byte(err.Message))
}

func clampDeadlineToMax(deadline, maxDeadline, now time.Time) time.Time {
	if !deadline.After(now) || !maxDeadline.After(now) {
		return time.Time{}
	}
	if deadline.After(maxDeadline) {
		return maxDeadline
	}
	return deadline
}

func stripPersistedAntigravityTransientNotFoundShadow(record CooldownStateRecord, now time.Time) (CooldownStateRecord, bool) {
	shadow := record.IndependentState
	if shadow == nil {
		return record, false
	}
	shadowHasTransient := record.IndependentTransientNotFoundUntil.After(now) || isAntigravityTransientNotFoundResultError(shadow.LastError)
	if !shadowHasTransient {
		return record, false
	}

	var (
		survivingDeadline time.Time
		survivingNonQuota time.Time
		survivingErr      *Error
	)
	if record.IndependentNonTransientNotFoundUntil.After(now) {
		survivingDeadline = laterTime(survivingDeadline, record.IndependentNonTransientNotFoundUntil)
		survivingNonQuota = laterTime(survivingNonQuota, record.IndependentNonTransientNotFoundUntil)
		if record.IndependentNonTransientNotFoundError != nil && !isAntigravityTransientNotFoundResultError(record.IndependentNonTransientNotFoundError) {
			survivingErr = cloneError(record.IndependentNonTransientNotFoundError)
		}
	}
	if indepForce := recordIndependentForceUntil(record); indepForce.After(now) {
		survivingDeadline = laterTime(survivingDeadline, indepForce)
		if !record.IndependentQuotaForceCooldownUntil.Equal(indepForce) {
			survivingNonQuota = laterTime(survivingNonQuota, indepForce)
		}
	}
	if record.IndependentQuotaForceCooldownUntil.After(now) {
		survivingDeadline = laterTime(survivingDeadline, record.IndependentQuotaForceCooldownUntil)
	}
	if shadow.Quota.Exceeded {
		qUntil := shadow.Quota.NextRecoverAt
		if qUntil.IsZero() {
			qUntil = shadow.NextRetryAfter
		}
		if qUntil.After(now) {
			survivingDeadline = laterTime(survivingDeadline, qUntil)
		}
	}

	stripped := record
	stripped.IndependentTransientNotFoundUntil = time.Time{}
	if !survivingDeadline.After(now) {
		stripped.IndependentState = nil
		stripped.IndependentCooldownSignals = nil
		stripped.IndependentForceCooldownUntil = time.Time{}
		stripped.IndependentQuotaForceCooldownUntil = time.Time{}
		stripped.IndependentNonQuotaCooldownUntil = time.Time{}
		stripped.IndependentNonCapacityCooldownUntil = time.Time{}
		stripped.IndependentNonAuthNonQuotaCooldownUntil = time.Time{}
		stripped.IndependentNonAuthNonCapacityCooldownUntil = time.Time{}
		stripped.IndependentNonTransientNotFoundUntil = time.Time{}
		stripped.IndependentNonTransientNotFoundError = nil
		return stripped, true
	}

	cleanShadow := shadow.cloneShallow()
	cleanShadow.NextRetryAfter = survivingDeadline
	cleanShadow.transientNotFoundUntil = time.Time{}
	if cleanShadow.Quota.Exceeded && !cleanShadow.Quota.NextRecoverAt.IsZero() && !cleanShadow.Quota.NextRecoverAt.After(now) {
		cleanShadow.Quota = QuotaState{}
	}
	if survivingErr != nil {
		cleanShadow.LastError = cloneError(survivingErr)
	} else if isAntigravityTransientNotFoundResultError(cleanShadow.LastError) {
		cleanShadow.LastError = nil
	}
	cleanShadow.StatusMessage = cooldownReason("", cleanShadow.Quota, cleanShadow.LastError)
	if cleanShadow.NonQuota != nil && isAntigravityTransientNotFoundResultError(cleanShadow.NonQuota.Error) {
		if survivingErr != nil {
			nq := cleanShadow.NonQuota.clone()
			nq.Error = cloneError(survivingErr)
			cleanShadow.NonQuota = nq
		} else if !cleanShadow.NonQuota.ForceUntil.After(now) && !cleanShadow.NonQuota.Challenge.NextRecoverAt.After(now) {
			cleanShadow.NonQuota = nil
		} else {
			nq := cleanShadow.NonQuota.clone()
			nq.Error = nil
			cleanShadow.NonQuota = nq
		}
	}
	stripped.IndependentState = cleanShadow
	stripped.IndependentNonQuotaCooldownUntil = clampDeadlineToMax(stripped.IndependentNonQuotaCooldownUntil, survivingNonQuota, now)
	stripped.IndependentNonCapacityCooldownUntil = clampDeadlineToMax(stripped.IndependentNonCapacityCooldownUntil, survivingNonQuota, now)
	stripped.IndependentNonAuthNonQuotaCooldownUntil = clampDeadlineToMax(stripped.IndependentNonAuthNonQuotaCooldownUntil, survivingNonQuota, now)
	stripped.IndependentNonAuthNonCapacityCooldownUntil = clampDeadlineToMax(stripped.IndependentNonAuthNonCapacityCooldownUntil, survivingNonQuota, now)
	return stripped, true
}

func stripPersistedAntigravityTransientNotFoundLayer(auth *Auth, record CooldownStateRecord, now time.Time) (CooldownStateRecord, bool) {
	if !isAntigravityCooldownProvider(auth, record) {
		return record, true
	}

	stripped, strippedShadow := stripPersistedAntigravityTransientNotFoundShadow(record, now)
	outerHasTransient := stripped.TransientNotFoundUntil.After(now) || isAntigravityTransientNotFoundResultError(stripped.LastError)
	if !outerHasTransient && !strippedShadow {
		return stripped, true
	}

	var (
		survivingDeadline time.Time
		survivingNonQuota time.Time
		survivingErr      *Error
	)
	if stripped.NonTransientNotFoundUntil.After(now) {
		survivingDeadline = laterTime(survivingDeadline, stripped.NonTransientNotFoundUntil)
		survivingNonQuota = laterTime(survivingNonQuota, stripped.NonTransientNotFoundUntil)
		if stripped.NonTransientNotFoundError != nil && !isAntigravityTransientNotFoundResultError(stripped.NonTransientNotFoundError) {
			survivingErr = cloneError(stripped.NonTransientNotFoundError)
		}
	}
	if stripped.IndependentState != nil && stripped.IndependentState.NextRetryAfter.After(now) {
		survivingDeadline = laterTime(survivingDeadline, stripped.IndependentState.NextRetryAfter)
		if stripped.IndependentNonQuotaCooldownUntil.After(now) {
			survivingNonQuota = laterTime(survivingNonQuota, stripped.IndependentNonQuotaCooldownUntil)
		}
	}
	if outerForce := recordOuterForceUntil(stripped); outerForce.After(now) {
		survivingDeadline = laterTime(survivingDeadline, outerForce)
		if !stripped.QuotaForceCooldownUntil.Equal(outerForce) {
			survivingNonQuota = laterTime(survivingNonQuota, outerForce)
		}
	}
	if stripped.QuotaForceCooldownUntil.After(now) {
		survivingDeadline = laterTime(survivingDeadline, stripped.QuotaForceCooldownUntil)
	}
	if stripped.Quota.Exceeded {
		qUntil := stripped.Quota.NextRecoverAt
		if qUntil.IsZero() {
			qUntil = stripped.NextRetryAfter
		}
		if qUntil.After(now) {
			survivingDeadline = laterTime(survivingDeadline, qUntil)
		}
	}
	if strings.TrimSpace(stripped.Model) == "" {
		for _, credDeadline := range []time.Time{
			stripped.CredentialRetryAfter,
			stripped.AuthCredentialRebindUntil,
			stripped.NonAuthCredentialRetryAfter,
			stripped.NonAuthCredentialRebindUntil,
		} {
			if credDeadline.After(now) {
				survivingDeadline = laterTime(survivingDeadline, credDeadline)
				survivingNonQuota = laterTime(survivingNonQuota, credDeadline)
			}
		}
		if survivingErr == nil && stripped.NonAuthCredentialLastError != nil && !isAntigravityTransientNotFoundResultError(stripped.NonAuthCredentialLastError) {
			survivingErr = cloneError(stripped.NonAuthCredentialLastError)
		}
	}

	if !survivingDeadline.After(now) {
		return CooldownStateRecord{}, false
	}

	stripped.TransientNotFoundUntil = time.Time{}
	stripped.NextRetryAfter = survivingDeadline
	stripped.NonQuotaCooldownUntil = clampDeadlineToMax(stripped.NonQuotaCooldownUntil, survivingNonQuota, now)
	stripped.NonCapacityCooldownUntil = clampDeadlineToMax(stripped.NonCapacityCooldownUntil, survivingNonQuota, now)
	stripped.NonAuthNonQuotaCooldownUntil = clampDeadlineToMax(stripped.NonAuthNonQuotaCooldownUntil, survivingNonQuota, now)
	stripped.NonAuthNonCapacityCooldownUntil = clampDeadlineToMax(stripped.NonAuthNonCapacityCooldownUntil, survivingNonQuota, now)
	if stripped.Quota.Exceeded && !stripped.Quota.NextRecoverAt.IsZero() && !stripped.Quota.NextRecoverAt.After(now) {
		stripped.Quota = QuotaState{}
	}
	if survivingErr != nil {
		stripped.LastError = survivingErr
	} else if isAntigravityTransientNotFoundResultError(stripped.LastError) {
		stripped.LastError = nil
	}
	stripped.Reason = cooldownReason("", stripped.Quota, stripped.LastError)
	if stripped.NonQuota != nil && isAntigravityTransientNotFoundResultError(stripped.NonQuota.Error) {
		if survivingErr != nil {
			nq := stripped.NonQuota.clone()
			nq.Error = cloneError(survivingErr)
			stripped.NonQuota = nq
		} else if !stripped.NonQuota.ForceUntil.After(now) && !stripped.NonQuota.Challenge.NextRecoverAt.After(now) {
			stripped.NonQuota = nil
		} else {
			nq := stripped.NonQuota.clone()
			nq.Error = nil
			stripped.NonQuota = nq
		}
	}
	return stripped, true
}

func restoreCredentialCooldown(auth *Auth, record CooldownStateRecord, now time.Time, refreshedOrReplaced, disableCooling, projected bool) bool {
	if auth == nil || strings.TrimSpace(record.AuthID) != auth.ID || !record.NextRetryAfter.After(now) || auth.Disabled || auth.Status == StatusDisabled || (disableCooling && !isForceCooldownRecordAt(record, now)) || hasUnauthorizedAuthFailure(auth) {
		return false
	}
	var keepRecord bool
	record, keepRecord = stripPersistedAntigravityTransientNotFoundLayer(auth, record, now)
	if !keepRecord {
		return false
	}
	updatedAt := record.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = now
	}
	reason := strings.TrimSpace(record.Reason)
	model := strings.TrimSpace(record.Model)
	quota := record.Quota
	if quota.Exceeded && quota.NextRecoverAt.IsZero() {
		quota.NextRecoverAt = record.NextRetryAfter
	}
	quota.cooldownEvaluated = quota.Exceeded
	if executorKeyFromAuth(auth) == "claude" || strings.EqualFold(strings.TrimSpace(record.Provider), "claude") {
		quota.cooldownSignals = sanitizePersistedClaudeCooldownSignals(record.CooldownSignals)
	}

	seedInitialForceCooldownDeadlines(auth)
	outerForceUntil := recordOuterForceUntil(record)
	indepForceUntil := recordIndependentForceUntil(record)
	lastRefreshedAt := auth.EffectiveLastRefreshedAt()
	skipRefreshClearableAuthLayer := refreshedOrReplaced || (!lastRefreshedAt.IsZero() && lastRefreshedAt.After(updatedAt))
	if model == "" {
		recordNonAuthRetry := record.NonAuthCredentialRetryAfter
		if !record.NonAuthCredentialRetryEvaluated && recordNonAuthRetry.IsZero() && record.CredentialRetryAfter.After(now) && !isRefreshClearableCredentialError(record.LastError) {
			recordNonAuthRetry = record.CredentialRetryAfter
		}
		recordNonAuthErr := record.NonAuthCredentialLastError
		if recordNonAuthErr == nil && !isRefreshClearableCredentialError(record.LastError) {
			recordNonAuthErr = record.LastError
		}
		credForce := recordCredQuotaForceUntil(record)
		authForce := recordAuthLevelForceUntil(record)
		if isLegacyAggregatedAuthRecord(record, auth.ModelStates, now) {
			authForce = time.Time{}
		}
		recordNextRetry := record.NextRetryAfter
		recordHadRefreshClearableAuthLayer := isRefreshClearableCredentialError(record.LastError) ||
			record.AuthCredentialRebindUntil.After(now) ||
			(record.CredentialRetryAfter.After(now) && record.CredentialRetryAfter.After(recordNonAuthRetry))
		if skipRefreshClearableAuthLayer && recordHadRefreshClearableAuthLayer {
			// Strip the refresh-cleared 401/invalid_grant layer first; only restore
			// auth unavailability from any independently surviving non-auth layer.
			recordNextRetry = time.Time{}
			for _, surviving := range []time.Time{
				recordNonAuthRetry,
				record.NonAuthCredentialRebindUntil,
				credForce,
				authForce,
				record.QuotaForceCooldownUntil,
			} {
				if surviving.After(now) && surviving.After(recordNextRetry) {
					recordNextRetry = surviving
				}
			}
			if quota.Exceeded && quota.NextRecoverAt.After(now) && quota.NextRecoverAt.After(recordNextRetry) {
				recordNextRetry = quota.NextRecoverAt
			}
			if recordNextRetry.IsZero() {
				return false
			}
		}

		prevNextRetry := auth.NextRetryAfter
		prevQuota := auth.Quota.Clone()
		prevUpdatedAt := auth.UpdatedAt
		prevLastErr := cloneError(auth.LastError)
		prevStatusMsg := auth.StatusMessage
		hadLiveAuthBlock := auth.Unavailable && (prevNextRetry.After(now) || (prevQuota.Exceeded && prevQuota.NextRecoverAt.After(now)))
		liveNewer := hadLiveAuthBlock && prevUpdatedAt.After(updatedAt)

		auth.Unavailable = true
		auth.Status = StatusError
		if prevNextRetry.After(now) && prevNextRetry.After(recordNextRetry) {
			auth.NextRetryAfter = prevNextRetry
		} else {
			auth.NextRetryAfter = recordNextRetry
		}
		mergedQuota := quota
		prevCredQuota := prevQuota.Exceeded && strings.TrimSpace(prevQuota.Reason) == "credential_quota" && prevQuota.NextRecoverAt.After(now)
		recCredQuota := quota.Exceeded && strings.TrimSpace(quota.Reason) == "credential_quota" && quota.NextRecoverAt.After(now)
		if prevCredQuota || recCredQuota {
			mergedQuota.Exceeded = true
			mergedQuota.Reason = "credential_quota"
			var credRecover time.Time
			if prevCredQuota {
				credRecover = prevQuota.NextRecoverAt
			}
			if recCredQuota && quota.NextRecoverAt.After(credRecover) {
				credRecover = quota.NextRecoverAt
			}
			mergedQuota.NextRecoverAt = credRecover
			if prevQuota.BackoffLevel > mergedQuota.BackoffLevel {
				mergedQuota.BackoffLevel = prevQuota.BackoffLevel
			}
			if prevCredQuota && (!recCredQuota || prevQuota.NextRecoverAt.After(quota.NextRecoverAt) || len(mergedQuota.cooldownSignals) == 0) {
				mergedQuota.cooldownSignals = prevQuota.cooldownSignals
			}
		} else if prevQuota.Exceeded && prevQuota.NextRecoverAt.After(now) {
			mergedQuota.Exceeded = true
			if prevQuota.NextRecoverAt.After(mergedQuota.NextRecoverAt) {
				mergedQuota.NextRecoverAt = prevQuota.NextRecoverAt
			}
			if prevQuota.BackoffLevel > mergedQuota.BackoffLevel {
				mergedQuota.BackoffLevel = prevQuota.BackoffLevel
			}
			if liveNewer && prevQuota.Reason != "" {
				mergedQuota.Reason = prevQuota.Reason
			} else if mergedQuota.Reason == "" {
				mergedQuota.Reason = prevQuota.Reason
			}
			if prevQuota.NextRecoverAt.After(quota.NextRecoverAt) || len(mergedQuota.cooldownSignals) == 0 {
				mergedQuota.cooldownSignals = prevQuota.cooldownSignals
			}
		}
		if mergedQuota.Exceeded && !mergedQuota.NextRecoverAt.IsZero() && !mergedQuota.NextRecoverAt.After(now) {
			mergedQuota = QuotaState{}
		}
		applyCooldownFields(&auth.Quota, mergedQuota)
		auth.Quota = mergeQuotaObservation(auth.Quota, prevQuota)
		auth.Quota = mergeQuotaObservation(auth.Quota, quota)
		if !record.QuotaObservedAt.IsZero() {
			auth.QuotaObservedAt = laterTime(auth.QuotaObservedAt, record.QuotaObservedAt)
		}
		if !record.QuotaResetAt.IsZero() {
			auth.QuotaResetAt = laterTime(auth.QuotaResetAt, record.QuotaResetAt)
		}
		if !record.FullQuotaResetAt.IsZero() {
			auth.FullQuotaResetAt = laterTime(auth.FullQuotaResetAt, record.FullQuotaResetAt)
		}
		if credForce.After(now) && credForce.After(auth.credQuotaForceUntil) {
			auth.credQuotaForceUntil = credForce
		}
		if authForce.After(now) && authForce.After(auth.forceCooldownUntil) {
			auth.forceCooldownUntil = authForce
		}
		if record.QuotaForceCooldownUntil.After(now) && record.QuotaForceCooldownUntil.After(auth.quotaForceCooldownUntil) {
			auth.quotaForceCooldownUntil = record.QuotaForceCooldownUntil
		}
		recordCredRetry := record.CredentialRetryAfter
		if skipRefreshClearableAuthLayer {
			recordCredRetry = recordNonAuthRetry
		}
		if recordCredRetry.After(now) && recordCredRetry.After(auth.credentialRetryAfter) {
			auth.credentialRetryAfter = recordCredRetry
		}
		if !skipRefreshClearableAuthLayer && record.AuthCredentialRebindUntil.After(now) && record.AuthCredentialRebindUntil.After(auth.authCredentialRebindUntil) {
			auth.authCredentialRebindUntil = record.AuthCredentialRebindUntil
		}
		if recordNonAuthRetry.After(now) {
			if recordNonAuthRetry.After(auth.nonAuthCredentialRetryAfter) {
				auth.nonAuthCredentialRetryAfter = recordNonAuthRetry
				if recordNonAuthErr != nil {
					auth.nonAuthCredentialLastError = cloneError(recordNonAuthErr)
				}
			} else if auth.nonAuthCredentialLastError == nil && recordNonAuthErr != nil {
				auth.nonAuthCredentialLastError = cloneError(recordNonAuthErr)
			}
			if recordNonAuthErr != nil && shouldRebindSessionAffinityOnError(recordNonAuthErr) && recordNonAuthRetry.After(auth.nonAuthCredentialRebindUntil) {
				auth.nonAuthCredentialRebindUntil = recordNonAuthRetry
			}
		}
		if record.NonAuthCredentialRebindUntil.After(now) && record.NonAuthCredentialRebindUntil.After(auth.nonAuthCredentialRebindUntil) {
			auth.nonAuthCredentialRebindUntil = record.NonAuthCredentialRebindUntil
		}
		recordNonQuota := record.NonQuotaCooldownUntil
		if skipRefreshClearableAuthLayer && recordHadRefreshClearableAuthLayer {
			// Derive surviving non-quota cooldown strictly from remaining non-auth
			// layers so a cleared 401 cannot keep a pure quota block marked non-quota.
			recordNonQuota = time.Time{}
			if recordNonAuthRetry.After(now) {
				recordNonQuota = recordNonAuthRetry
			}
			if record.NonAuthCredentialRebindUntil.After(now) && record.NonAuthCredentialRebindUntil.After(recordNonQuota) {
				recordNonQuota = record.NonAuthCredentialRebindUntil
			}
			if authForce.After(now) && !record.QuotaForceCooldownUntil.Equal(authForce) && authForce.After(recordNonQuota) {
				recordNonQuota = authForce
			}
		}
		if recordNonQuota.After(now) && recordNonQuota.After(auth.nonQuotaCooldownUntil) {
			auth.nonQuotaCooldownUntil = recordNonQuota
		}
		if record.NonTransientNotFoundUntil.After(now) && record.NonTransientNotFoundUntil.After(auth.nonTransientNotFoundUntil) {
			auth.nonTransientNotFoundUntil = record.NonTransientNotFoundUntil
			auth.nonTransientNotFoundError = cloneError(record.NonTransientNotFoundError)
		}
		auth.forceCooldownSeeded = true
		auth.Generation++
		recordLastErr := record.LastError
		if skipRefreshClearableAuthLayer && isRefreshClearableCredentialError(recordLastErr) {
			recordLastErr = recordNonAuthErr
		}
		if liveNewer {
			auth.UpdatedAt = prevUpdatedAt
			if prevStatusMsg != "" {
				auth.StatusMessage = prevStatusMsg
			} else if reason != "" {
				auth.StatusMessage = reason
			}
			if prevLastErr != nil {
				auth.LastError = prevLastErr
			} else {
				auth.LastError = cloneError(recordLastErr)
			}
		} else {
			auth.UpdatedAt = updatedAt
			if reason != "" && !(skipRefreshClearableAuthLayer && isRefreshClearableCredentialError(record.LastError)) {
				auth.StatusMessage = reason
			} else if recordLastErr != nil && recordLastErr.Message != "" {
				auth.StatusMessage = recordLastErr.Message
			}
			if prevLastErr != nil && skipRefreshClearableAuthLayer && isRefreshClearableCredentialError(record.LastError) {
				auth.LastError = prevLastErr
			} else {
				auth.LastError = cloneError(recordLastErr)
			}
		}
		return true
	}

	isWrappedRecord := record.IndependentState != nil || record.CredentialQuotaPropagated || strings.TrimSpace(quota.Reason) == "credential_quota"
	var recordModelForceUntil time.Time
	if !isWrappedRecord && outerForceUntil.After(now) {
		recordModelForceUntil = outerForceUntil
	}
	var recordQuotaForceUntil time.Time
	if !isWrappedRecord && record.QuotaForceCooldownUntil.After(now) {
		recordQuotaForceUntil = record.QuotaForceCooldownUntil
	}
	const refreshClearableAuthCooldownWindow = 30 * time.Minute
	var recordNonQuotaUntil time.Time
	var recordNonCapacityUntil time.Time
	if record.NonQuotaCooldownUntil.After(now) {
		recordNonQuotaUntil = record.NonQuotaCooldownUntil
	}
	recordNonAuthNonQuotaUntil := time.Time{}
	if record.NonAuthNonQuotaCooldownUntil.After(now) {
		recordNonAuthNonQuotaUntil = record.NonAuthNonQuotaCooldownUntil
	}
	recordNonAuthNonCapacityUntil := time.Time{}
	if record.NonAuthNonCapacityCooldownUntil.After(now) {
		recordNonAuthNonCapacityUntil = record.NonAuthNonCapacityCooldownUntil
	}
	recordIsStrippedCapacity503 := record.LastError == nil &&
		recordNonAuthNonQuotaUntil.After(now) &&
		!recordNonAuthNonCapacityUntil.After(now)
	if record.NonCapacityCooldownUntil.After(now) {
		recordNonCapacityUntil = record.NonCapacityCooldownUntil
	} else if recordNonQuotaUntil.After(now) &&
		!isNonForcedAntigravityCapacity503ResultError(record.LastError) &&
		!recordIsStrippedCapacity503 {
		recordNonCapacityUntil = recordNonQuotaUntil
	}
	indepNonAuthNonQuotaUntil := time.Time{}
	if record.IndependentNonAuthNonQuotaCooldownUntil.After(now) {
		indepNonAuthNonQuotaUntil = record.IndependentNonAuthNonQuotaCooldownUntil
	}
	indepNonAuthNonCapacityUntil := time.Time{}
	if record.IndependentNonAuthNonCapacityCooldownUntil.After(now) {
		indepNonAuthNonCapacityUntil = record.IndependentNonAuthNonCapacityCooldownUntil
	}
	// Legacy pre-upgrade snapshots omit NonAuthNonQuotaCooldownUntil /
	// IndependentNonAuthNonQuotaCooldownUntil. Preserve any non-quota deadline
	// that strictly exceeds the fixed 30m refresh-clearable 401 window (e.g.
	// a 12h model-level 404) while still stripping pure 30m 401 deadlines.
	legacyOuter401WindowEnd := updatedAt.Add(refreshClearableAuthCooldownWindow)
	if recordNonAuthNonQuotaUntil.IsZero() && recordNonQuotaUntil.After(now) && recordNonQuotaUntil.After(legacyOuter401WindowEnd) {
		recordNonAuthNonQuotaUntil = recordNonQuotaUntil
		if recordNonCapacityUntil.After(now) && recordNonCapacityUntil.After(legacyOuter401WindowEnd) {
			recordNonAuthNonCapacityUntil = recordNonCapacityUntil
		}
	}
	legacyIndep401WindowEnd := legacyOuter401WindowEnd
	if record.IndependentState != nil && !record.IndependentState.UpdatedAt.IsZero() {
		legacyIndep401WindowEnd = laterTime(record.IndependentState.UpdatedAt, record.IndependentState.AccountEventAt).Add(refreshClearableAuthCooldownWindow)
	}
	if indepNonAuthNonQuotaUntil.IsZero() && record.IndependentNonQuotaCooldownUntil.After(now) && record.IndependentNonQuotaCooldownUntil.After(legacyIndep401WindowEnd) {
		indepNonAuthNonQuotaUntil = record.IndependentNonQuotaCooldownUntil
		if record.IndependentNonCapacityCooldownUntil.After(now) && record.IndependentNonCapacityCooldownUntil.After(legacyIndep401WindowEnd) {
			indepNonAuthNonCapacityUntil = record.IndependentNonCapacityCooldownUntil
		} else if record.IndependentNonCapacityCooldownUntil.IsZero() && record.IndependentState != nil && !isNonForcedAntigravityCapacity503ResultError(record.IndependentState.LastError) {
			indepNonAuthNonCapacityUntil = indepNonAuthNonQuotaUntil
		}
	}
	var restoredShadow *ModelState
	strippedRefreshClearableShadow := false
	if isWrappedRecord && record.IndependentState != nil {
		if skipRefreshClearableAuthLayer &&
			isRefreshClearableCredentialError(record.IndependentState.LastError) &&
			!record.IndependentState.Quota.Exceeded &&
			!indepForceUntil.After(now) &&
			!record.IndependentQuotaForceCooldownUntil.After(now) &&
			!indepNonAuthNonQuotaUntil.After(now) {
			strippedRefreshClearableShadow = true
		} else {
			restoredShadow = record.IndependentState.cloneShallow()
			if skipRefreshClearableAuthLayer && isRefreshClearableCredentialError(restoredShadow.LastError) {
				// IndependentState carries a surviving quota, force, or non-401
				// non-quota layer alongside a refresh-cleared 401; strip the 401
				// error and derive deadlines strictly from surviving layers.
				strippedRefreshClearableShadow = true
				survivingShadow := time.Time{}
				if restoredShadow.Quota.Exceeded && restoredShadow.Quota.NextRecoverAt.After(now) && restoredShadow.Quota.NextRecoverAt.After(survivingShadow) {
					survivingShadow = restoredShadow.Quota.NextRecoverAt
				}
				if indepForceUntil.After(now) && indepForceUntil.After(survivingShadow) {
					survivingShadow = indepForceUntil
				}
				if record.IndependentQuotaForceCooldownUntil.After(now) && record.IndependentQuotaForceCooldownUntil.After(survivingShadow) {
					survivingShadow = record.IndependentQuotaForceCooldownUntil
				}
				if indepNonAuthNonQuotaUntil.After(now) && indepNonAuthNonQuotaUntil.After(survivingShadow) {
					survivingShadow = indepNonAuthNonQuotaUntil
				}
				if survivingShadow.IsZero() {
					restoredShadow = nil
				} else {
					restoredShadow.NextRetryAfter = survivingShadow
					restoredShadow.LastError = nil
					if restoredShadow.Quota.Exceeded && restoredShadow.Quota.Reason != "" {
						restoredShadow.StatusMessage = restoredShadow.Quota.Reason
					} else {
						restoredShadow.StatusMessage = ""
					}
					shadowNonQuota := indepNonAuthNonQuotaUntil
					shadowNonCapacity := indepNonAuthNonCapacityUntil
					if indepForceUntil.After(now) && !record.IndependentQuotaForceCooldownUntil.Equal(indepForceUntil) {
						if indepForceUntil.After(shadowNonQuota) {
							shadowNonQuota = indepForceUntil
						}
						if indepForceUntil.After(shadowNonCapacity) {
							shadowNonCapacity = indepForceUntil
						}
					}
					restoredShadow.nonQuotaCooldownUntil = shadowNonQuota
					restoredShadow.nonCapacityCooldownUntil = shadowNonCapacity
					restoredShadow.nonAuthNonQuotaCooldownUntil = indepNonAuthNonQuotaUntil
					restoredShadow.nonAuthNonCapacityCooldownUntil = indepNonAuthNonCapacityUntil
				}
			}
		}
	}
	recordModelNextRetry := record.NextRetryAfter
	recordModelLastErr := cloneError(record.LastError)
	recordModelReason := reason
	outerIsRefreshClearable := isRefreshClearableCredentialError(record.LastError)
	if skipRefreshClearableAuthLayer && (outerIsRefreshClearable || strippedRefreshClearableShadow) {
		// Drop refresh-cleared model 401/invalid_grant layers (both unwrapped
		// and wrapped) before touching auth.ModelStates, retaining only
		// independently surviving quota, force, non-401 non-quota, or shadow deadlines.
		survivingRetry := time.Time{}
		if quota.Exceeded && quota.NextRecoverAt.After(now) && quota.NextRecoverAt.After(survivingRetry) {
			survivingRetry = quota.NextRecoverAt
		}
		if recordModelForceUntil.After(now) && recordModelForceUntil.After(survivingRetry) {
			survivingRetry = recordModelForceUntil
		}
		if recordQuotaForceUntil.After(now) && recordQuotaForceUntil.After(survivingRetry) {
			survivingRetry = recordQuotaForceUntil
		}
		if isWrappedRecord && outerForceUntil.After(now) && outerForceUntil.After(survivingRetry) {
			survivingRetry = outerForceUntil
		}
		if recordNonAuthNonQuotaUntil.After(now) && recordNonAuthNonQuotaUntil.After(survivingRetry) {
			survivingRetry = recordNonAuthNonQuotaUntil
		}
		if restoredShadow != nil && restoredShadow.NextRetryAfter.After(now) && restoredShadow.NextRetryAfter.After(survivingRetry) {
			survivingRetry = restoredShadow.NextRetryAfter
		}
		if survivingRetry.IsZero() {
			return false
		}
		recordModelNextRetry = survivingRetry
		if outerIsRefreshClearable {
			recordModelLastErr = nil
			if quota.Exceeded && quota.Reason != "" {
				recordModelReason = quota.Reason
			} else {
				recordModelReason = ""
			}
		}
		recordNonQuotaUntil = recordNonAuthNonQuotaUntil
		recordNonCapacityUntil = recordNonAuthNonCapacityUntil
		if recordModelForceUntil.After(now) && !recordQuotaForceUntil.Equal(recordModelForceUntil) {
			if recordModelForceUntil.After(recordNonQuotaUntil) {
				recordNonQuotaUntil = recordModelForceUntil
			}
			if recordModelForceUntil.After(recordNonCapacityUntil) {
				recordNonCapacityUntil = recordModelForceUntil
			}
		}
		if restoredShadow != nil {
			if strippedRefreshClearableShadow {
				if restoredShadow.nonQuotaCooldownUntil.After(recordNonQuotaUntil) {
					recordNonQuotaUntil = restoredShadow.nonQuotaCooldownUntil
				}
				if restoredShadow.nonCapacityCooldownUntil.After(recordNonCapacityUntil) {
					recordNonCapacityUntil = restoredShadow.nonCapacityCooldownUntil
				}
			} else {
				if record.IndependentNonQuotaCooldownUntil.After(now) && record.IndependentNonQuotaCooldownUntil.After(recordNonQuotaUntil) {
					recordNonQuotaUntil = record.IndependentNonQuotaCooldownUntil
				}
				if record.IndependentNonCapacityCooldownUntil.After(now) {
					if record.IndependentNonCapacityCooldownUntil.After(recordNonCapacityUntil) {
						recordNonCapacityUntil = record.IndependentNonCapacityCooldownUntil
					}
				} else if record.IndependentNonQuotaCooldownUntil.After(now) &&
					!isNonForcedAntigravityCapacity503ResultError(restoredShadow.LastError) &&
					!(restoredShadow.LastError == nil && indepNonAuthNonQuotaUntil.After(now) && !indepNonAuthNonCapacityUntil.After(now)) &&
					record.IndependentNonQuotaCooldownUntil.After(recordNonCapacityUntil) {
					recordNonCapacityUntil = record.IndependentNonQuotaCooldownUntil
				}
			}
		}
	}
	if isWrappedRecord && outerForceUntil.After(now) && outerForceUntil.After(auth.credQuotaForceUntil) {
		auth.credQuotaForceUntil = outerForceUntil
	}
	var state *ModelState
	if projected {
		state = ensureModelState(auth, model)
	} else {
		// Restore standalone rows under their stored IDs. Only catalog reconciliation
		// can distinguish a historical source spelling from a published route alias.
		state = ensureStoredModelState(auth, model)
	}
	// Candidate independent layers for a wrapped record: the live shadow, or
	// — when the live state is still unwrapped — the live state itself (a
	// delayed store load must never erase a newer independent cooldown that
	// was recorded after the snapshot was taken). A legacy pre-fix reporting
	// state (reason "quota" whose own error is the explicit daily/weekly
	// exhaustion message) is credential-derived and must not be captured;
	// genuine model-scoped 429s carry different messages and stay eligible.
	seedModelForceCooldownDeadline(state)
	liveShadow := state.credentialQuotaShadow.cloneShallow()
	// A host may already have restored the public fields of this exact record.
	// The reporting model can be labelled "quota" even though its outer layer
	// belongs to the account. Only the stored shadow is independent in that case.
	sameOuter := projected && isWrappedRecord && state.NextRetryAfter.Equal(record.NextRetryAfter) && cooldownQuotaEqual(state.Quota, record.Quota) &&
		cooldownErrorEqual(state.LastError, record.LastError)
	if liveShadow == nil && !sameOuter && !state.credentialQuotaPropagated && state.Quota.Reason != "credential_quota" &&
		isModelStateActiveCooldown(state, now) && !isDevinQuotaExhaustionMessage(devinStateErrorText(state)) {
		liveShadow = state.cloneShallow()
	}
	wasLiveWrapped := state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota" ||
		(auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now))
	executedAt := record.ModelExecutedAt
	if executedAt.IsZero() && record.AccountEventAt.IsZero() {
		executedAt = updatedAt
	}
	recordQuotaResetFence := record.QuotaResetFenceAt
	if record.IndependentState != nil {
		recordQuotaResetFence = laterTime(recordQuotaResetFence, record.IndependentState.QuotaResetFenceAt)
	}
	mergeModelState(state, &ModelState{
		Unavailable:                     true,
		Status:                          StatusError,
		StatusMessage:                   recordModelReason,
		NextRetryAfter:                  recordModelNextRetry,
		Quota:                           quota,
		LastError:                       recordModelLastErr,
		UpdatedAt:                       executedAt,
		AccountEventAt:                  record.AccountEventAt,
		LastObservedAt:                  record.LastObservedAt,
		QuotaObservedAt:                 record.QuotaObservedAt,
		QuotaResetAt:                    record.QuotaResetAt,
		QuotaResetFenceAt:               recordQuotaResetFence,
		NonQuota:                        record.NonQuota.clone(),
		forceCooldownUntil:              recordModelForceUntil,
		quotaForceCooldownUntil:         recordQuotaForceUntil,
		nonQuotaCooldownUntil:           recordNonQuotaUntil,
		nonCapacityCooldownUntil:        recordNonCapacityUntil,
		nonAuthNonQuotaCooldownUntil:    recordNonAuthNonQuotaUntil,
		nonAuthNonCapacityCooldownUntil: recordNonAuthNonCapacityUntil,
		nonTransientNotFoundUntil:       record.NonTransientNotFoundUntil,
		nonTransientNotFoundError:       cloneError(record.NonTransientNotFoundError),
		forceCooldownSeeded:             true,
	})
	// The persisted independent layer joins the merge newest-wins; a newer
	// live independent layer (shadow or freshly captured unwrapped state,
	// e.g. an own failure recorded during a delayed store load) is never
	// clobbered by the older record. A wrapped record is any record whose
	// outer reason is the propagated credential quota.
	if !isWrappedRecord && wasLiveWrapped {
		// An unwrapped independent record landing beneath a live wrap becomes
		// the model's independent layer (unless it is itself a legacy
		// credential-derived exhaustion state); the merged outer fields keep
		// presenting the propagated credential quota.
		if !isDevinQuotaExhaustionMessage(devinRecordErrorText(record)) {
			recordShadow := &ModelState{
				Unavailable:                     true,
				Status:                          StatusError,
				StatusMessage:                   recordModelReason,
				NextRetryAfter:                  recordModelNextRetry,
				Quota:                           quota,
				LastError:                       cloneError(recordModelLastErr),
				UpdatedAt:                       executedAt,
				AccountEventAt:                  record.AccountEventAt,
				LastObservedAt:                  record.LastObservedAt,
				QuotaObservedAt:                 record.QuotaObservedAt,
				QuotaResetAt:                    record.QuotaResetAt,
				QuotaResetFenceAt:               record.QuotaResetFenceAt,
				NonQuota:                        record.NonQuota.clone(),
				forceCooldownUntil:              recordModelForceUntil,
				quotaForceCooldownUntil:         recordQuotaForceUntil,
				nonQuotaCooldownUntil:           recordNonQuotaUntil,
				nonCapacityCooldownUntil:        recordNonCapacityUntil,
				nonAuthNonQuotaCooldownUntil:    recordNonAuthNonQuotaUntil,
				nonAuthNonCapacityCooldownUntil: recordNonAuthNonCapacityUntil,
				nonTransientNotFoundUntil:       record.NonTransientNotFoundUntil,
				nonTransientNotFoundError:       cloneError(record.NonTransientNotFoundError),
				forceCooldownSeeded:             true,
			}
			preferred := state.credentialQuotaShadow.cloneShallow()
			if liveShadow != nil {
				preferred = mergeModelState(preferred, liveShadow.cloneShallow())
			}
			preferred = mergeModelState(preferred, recordShadow)
			state.credentialQuotaShadow = preferred
		}
		state.credentialQuotaPropagated = true
		applyCooldownFields(&state.Quota, QuotaState{
			Exceeded:        true,
			Reason:          "credential_quota",
			NextRecoverAt:   auth.Quota.NextRecoverAt,
			BackoffLevel:    auth.Quota.BackoffLevel,
			cooldownSignals: auth.Quota.cooldownSignals,
		})
		if state.NextRetryAfter.Before(auth.Quota.NextRecoverAt) {
			state.NextRetryAfter = auth.Quota.NextRecoverAt
		}
		if state.credentialQuotaShadow != nil && state.credentialQuotaShadow.NextRetryAfter.After(state.NextRetryAfter) {
			state.NextRetryAfter = state.credentialQuotaShadow.NextRetryAfter
		}
		state.Unavailable = true
		state.Status = StatusError
	} else if isWrappedRecord {
		state.credentialQuotaPropagated = record.CredentialQuotaPropagated || strings.TrimSpace(quota.Reason) == "credential_quota"
		if restoredShadow != nil {
			restoredShadow.Quota.cooldownEvaluated = restoredShadow.Quota.Exceeded
			if indepForceUntil.After(restoredShadow.forceCooldownUntil) {
				restoredShadow.forceCooldownUntil = indepForceUntil
			}
			if record.IndependentQuotaForceCooldownUntil.After(now) && record.IndependentQuotaForceCooldownUntil.After(restoredShadow.quotaForceCooldownUntil) {
				restoredShadow.quotaForceCooldownUntil = record.IndependentQuotaForceCooldownUntil
			}
			if indepNonAuthNonQuotaUntil.After(now) && indepNonAuthNonQuotaUntil.After(restoredShadow.nonAuthNonQuotaCooldownUntil) {
				restoredShadow.nonAuthNonQuotaCooldownUntil = indepNonAuthNonQuotaUntil
			}
			if indepNonAuthNonCapacityUntil.After(now) && indepNonAuthNonCapacityUntil.After(restoredShadow.nonAuthNonCapacityCooldownUntil) {
				restoredShadow.nonAuthNonCapacityCooldownUntil = indepNonAuthNonCapacityUntil
			}
			if record.IndependentNonTransientNotFoundUntil.After(now) && record.IndependentNonTransientNotFoundUntil.After(restoredShadow.nonTransientNotFoundUntil) {
				restoredShadow.nonTransientNotFoundUntil = record.IndependentNonTransientNotFoundUntil
				restoredShadow.nonTransientNotFoundError = cloneError(record.IndependentNonTransientNotFoundError)
			}
			if !strippedRefreshClearableShadow {
				if record.IndependentNonQuotaCooldownUntil.After(now) && record.IndependentNonQuotaCooldownUntil.After(restoredShadow.nonQuotaCooldownUntil) {
					restoredShadow.nonQuotaCooldownUntil = record.IndependentNonQuotaCooldownUntil
				}
				if record.IndependentNonCapacityCooldownUntil.After(now) {
					if record.IndependentNonCapacityCooldownUntil.After(restoredShadow.nonCapacityCooldownUntil) {
						restoredShadow.nonCapacityCooldownUntil = record.IndependentNonCapacityCooldownUntil
					}
				} else if record.IndependentNonQuotaCooldownUntil.After(now) &&
					!isNonForcedAntigravityCapacity503ResultError(restoredShadow.LastError) &&
					!(restoredShadow.LastError == nil && indepNonAuthNonQuotaUntil.After(now) && !indepNonAuthNonCapacityUntil.After(now)) &&
					record.IndependentNonQuotaCooldownUntil.After(restoredShadow.nonCapacityCooldownUntil) {
					restoredShadow.nonCapacityCooldownUntil = record.IndependentNonQuotaCooldownUntil
				}
			}
			restoredShadow.forceCooldownSeeded = true
			if executorKeyFromAuth(auth) == "claude" || strings.EqualFold(strings.TrimSpace(record.Provider), "claude") {
				restoredShadow.Quota.cooldownSignals = sanitizePersistedClaudeCooldownSignals(record.IndependentCooldownSignals)
			}
		}
		state.credentialQuotaShadow = mergeModelState(liveShadow, restoredShadow)
		if state.credentialQuotaShadow != nil && state.credentialQuotaShadow.NextRetryAfter.After(state.NextRetryAfter) {
			state.NextRetryAfter = state.credentialQuotaShadow.NextRetryAfter
		}
	}
	auth.forceCooldownSeeded = true
	auth.Generation++
	if updatedAt.After(auth.UpdatedAt) {
		auth.UpdatedAt = updatedAt
	}
	updateAggregatedAvailability(auth, now)
	return true
}

func isForceCooldownError(err *Error) bool {
	return err != nil && err.Code == ErrorCodeForceCooldown
}

func recordOuterForceUntil(record CooldownStateRecord) time.Time {
	if record.ForceCooldownEvaluated {
		return record.ForceCooldownUntil
	}
	if isForceCooldownError(record.LastError) {
		return record.NextRetryAfter
	}
	return time.Time{}
}

func recordCredQuotaForceUntil(record CooldownStateRecord) time.Time {
	if record.ForceCooldownEvaluated {
		return record.CredQuotaForceCooldownUntil
	}
	if strings.TrimSpace(record.Quota.Reason) == "credential_quota" && isForceCooldownError(record.LastError) {
		if !record.Quota.NextRecoverAt.IsZero() {
			return record.Quota.NextRecoverAt
		}
		return record.NextRetryAfter
	}
	return time.Time{}
}

func recordAuthLevelForceUntil(record CooldownStateRecord) time.Time {
	if record.ForceCooldownEvaluated {
		return record.ForceCooldownUntil
	}
	if strings.TrimSpace(record.Quota.Reason) != "credential_quota" && isForceCooldownError(record.LastError) {
		return record.NextRetryAfter
	}
	return time.Time{}
}

// isLegacyAggregatedAuthRecord reports whether a pre-ForceCooldownEvaluated
// Model=="" record is merely the updateAggregatedAvailability copy of
// auth.ModelStates rather than an independent model-less cooldown.
func isLegacyAggregatedAuthRecord(record CooldownStateRecord, states map[string]*ModelState, now time.Time) bool {
	if record.ForceCooldownEvaluated || len(states) == 0 || strings.TrimSpace(record.Quota.Reason) == "credential_quota" {
		return false
	}
	var earliestRetry time.Time
	matchedOrigin := false
	hasState := false
	for _, st := range states {
		if st == nil {
			continue
		}
		hasState = true
		if st.Status == StatusDisabled {
			continue
		}
		if !st.Unavailable || st.NextRetryAfter.IsZero() || !st.NextRetryAfter.After(now) {
			return false
		}
		if earliestRetry.IsZero() || st.NextRetryAfter.Before(earliestRetry) {
			earliestRetry = st.NextRetryAfter
		}
		if st.UpdatedAt.Equal(record.UpdatedAt) && cooldownErrorEqual(st.LastError, record.LastError) {
			matchedOrigin = true
		}
	}
	return hasState && matchedOrigin && !earliestRetry.IsZero() && record.NextRetryAfter.Equal(earliestRetry)
}

func recordIndependentForceUntil(record CooldownStateRecord) time.Time {
	if record.IndependentState == nil {
		return time.Time{}
	}
	if record.ForceCooldownEvaluated {
		return record.IndependentForceCooldownUntil
	}
	if isForceCooldownError(record.IndependentState.LastError) {
		return record.IndependentState.NextRetryAfter
	}
	return time.Time{}
}

func isForceCooldownRecordAt(record CooldownStateRecord, now time.Time) bool {
	if strings.TrimSpace(record.Model) == "" {
		return recordAuthLevelForceUntil(record).After(now) || recordCredQuotaForceUntil(record).After(now)
	}
	return recordOuterForceUntil(record).After(now) || recordIndependentForceUntil(record).After(now)
}

// Pure read-only force deadline accessors safe under RLock.
func effectiveCredQuotaForceUntil(auth *Auth) time.Time {
	if auth == nil {
		return time.Time{}
	}
	if auth.forceCooldownSeeded {
		return auth.credQuotaForceUntil
	}
	if isForceCooldownError(auth.LastError) && auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" {
		return auth.Quota.NextRecoverAt
	}
	return time.Time{}
}

func effectiveAuthForceUntil(auth *Auth) time.Time {
	if auth == nil {
		return time.Time{}
	}
	if auth.forceCooldownSeeded {
		return auth.forceCooldownUntil
	}
	if len(auth.ModelStates) == 0 && isForceCooldownError(auth.LastError) {
		return auth.NextRetryAfter
	}
	return time.Time{}
}

func effectiveModelForceUntil(state *ModelState) time.Time {
	if state == nil {
		return time.Time{}
	}
	if state.forceCooldownSeeded {
		return state.forceCooldownUntil
	}
	isWrapped := state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota"
	if !isWrapped && isForceCooldownError(state.LastError) {
		return state.NextRetryAfter
	}
	return time.Time{}
}

func seedModelForceCooldownDeadline(state *ModelState) {
	if state == nil {
		return
	}
	if state.credentialQuotaShadow != nil {
		seedModelForceCooldownDeadline(state.credentialQuotaShadow)
	}
	if state.forceCooldownSeeded {
		return
	}
	state.forceCooldownSeeded = true
	isWrapped := state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota"
	if !isWrapped && isForceCooldownError(state.LastError) && !state.NextRetryAfter.IsZero() {
		state.forceCooldownUntil = state.NextRetryAfter
		if isQuotaCooldownResultError(state.LastError) {
			state.quotaForceCooldownUntil = state.NextRetryAfter
		}
	}
}

// seedInitialForceCooldownDeadlines initializes explicit force-cooldown provenance
// once from pre-populated Auth/ModelState struct literals before runtime updates.
func seedInitialForceCooldownDeadlines(auth *Auth) {
	if auth == nil {
		return
	}
	for _, state := range auth.ModelStates {
		seedModelForceCooldownDeadline(state)
	}
	if auth.forceCooldownSeeded {
		return
	}
	auth.forceCooldownSeeded = true
	if !isForceCooldownError(auth.LastError) {
		return
	}
	if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && !auth.Quota.NextRecoverAt.IsZero() {
		auth.credQuotaForceUntil = auth.Quota.NextRecoverAt
	} else if len(auth.ModelStates) == 0 && !auth.NextRetryAfter.IsZero() {
		auth.forceCooldownUntil = auth.NextRetryAfter
	}
}

func clampStateToForceDeadline(state *ModelState, now time.Time) (kept bool, mutated bool) {
	if state == nil {
		return false, false
	}
	seedModelForceCooldownDeadline(state)
	if !state.forceCooldownUntil.After(now) || !state.NextRetryAfter.After(now) {
		return false, false
	}
	if state.NextRetryAfter.After(state.forceCooldownUntil) {
		state.NextRetryAfter = state.forceCooldownUntil
		mutated = true
	}
	if state.Quota.Exceeded && state.Quota.NextRecoverAt.After(state.forceCooldownUntil) {
		state.Quota.NextRecoverAt = state.forceCooldownUntil
		mutated = true
	}
	return true, mutated
}

// clearDisabledCooldownStateForAuth clears ordinary cooldown/quota state for an auth
// under disable-cooling while preserving active ErrorCodeForceCooldown deadlines.
func clearDisabledCooldownStateForAuth(auth *Auth, now time.Time) bool {
	if auth == nil || hasUnauthorizedAuthFailure(auth) {
		return false
	}
	seedInitialForceCooldownDeadlines(auth)

	keepCredQuotaForce := auth.Quota.Exceeded &&
		auth.Quota.Reason == "credential_quota" &&
		auth.credQuotaForceUntil.After(now) &&
		auth.Quota.NextRecoverAt.After(now)
	keepAuthLevelForce := auth.Unavailable &&
		auth.forceCooldownUntil.After(now) &&
		auth.NextRetryAfter.After(now)
	combinedAuthForceUntil := time.Time{}
	if keepCredQuotaForce {
		combinedAuthForceUntil = auth.credQuotaForceUntil
	}
	if keepAuthLevelForce && auth.forceCooldownUntil.After(combinedAuthForceUntil) {
		combinedAuthForceUntil = auth.forceCooldownUntil
	}

	if len(auth.ModelStates) == 0 {
		if keepCredQuotaForce || keepAuthLevelForce {
			changed := false
			if !keepCredQuotaForce && !auth.credQuotaForceUntil.IsZero() {
				auth.credQuotaForceUntil = time.Time{}
				changed = true
			}
			if !keepAuthLevelForce && !auth.forceCooldownUntil.IsZero() {
				auth.forceCooldownUntil = time.Time{}
				changed = true
			}
			if !auth.credentialRetryAfter.IsZero() || !auth.authCredentialRebindUntil.IsZero() || !auth.nonAuthCredentialRetryAfter.IsZero() || !auth.nonAuthCredentialRebindUntil.IsZero() {
				auth.credentialRetryAfter = time.Time{}
				auth.authCredentialRebindUntil = time.Time{}
				auth.nonAuthCredentialRetryAfter = time.Time{}
				auth.nonAuthCredentialLastError = nil
				auth.nonAuthCredentialRebindUntil = time.Time{}
				changed = true
			}
			if keepCredQuotaForce {
				if !auth.Quota.NextRecoverAt.Equal(auth.credQuotaForceUntil) {
					auth.Quota.NextRecoverAt = auth.credQuotaForceUntil
					changed = true
				}
			} else if auth.Quota.Reason == "credential_quota" {
				applyCooldownFields(&auth.Quota, QuotaState{})
				changed = true
			} else if auth.Quota.Exceeded && auth.Quota.NextRecoverAt.After(combinedAuthForceUntil) {
				auth.Quota.NextRecoverAt = combinedAuthForceUntil
				changed = true
			}
			if !auth.NextRetryAfter.Equal(combinedAuthForceUntil) {
				auth.NextRetryAfter = combinedAuthForceUntil
				changed = true
			}
			if changed {
				auth.Generation++
				auth.UpdatedAt = now
			}
			return changed
		}
		return clearCooldownStateForAuth(auth, now)
	}

	savedAuthNextRetry := combinedAuthForceUntil
	savedAuthQuota := cooldownFieldsOf(auth.Quota)
	if !keepCredQuotaForce {
		if savedAuthQuota.Reason == "credential_quota" {
			savedAuthQuota = QuotaState{}
		} else if keepAuthLevelForce && savedAuthQuota.Exceeded && savedAuthQuota.NextRecoverAt.After(auth.forceCooldownUntil) {
			savedAuthQuota.NextRecoverAt = auth.forceCooldownUntil
		}
	}

	changed := false
	if keepCredQuotaForce {
		if !auth.Quota.NextRecoverAt.Equal(auth.credQuotaForceUntil) {
			auth.Quota.NextRecoverAt = auth.credQuotaForceUntil
			changed = true
		}
		if !auth.NextRetryAfter.Equal(combinedAuthForceUntil) {
			auth.NextRetryAfter = combinedAuthForceUntil
			changed = true
		}
	}

	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		isWrapped := state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota"
		if isWrapped {
			if keepCredQuotaForce {
				var shadowDeadline time.Time
				if state.credentialQuotaShadow != nil {
					keptShadow, mutatedShadow := clampStateToForceDeadline(state.credentialQuotaShadow, now)
					if !keptShadow {
						state.credentialQuotaShadow = nil
						state.UpdatedAt = now
						changed = true
					} else {
						shadowDeadline = state.credentialQuotaShadow.NextRetryAfter
						if mutatedShadow {
							state.UpdatedAt = now
							changed = true
						}
					}
				}
				effectiveOuter := auth.credQuotaForceUntil
				if shadowDeadline.After(effectiveOuter) {
					effectiveOuter = shadowDeadline
				}
				if state.Quota.NextRecoverAt.After(auth.credQuotaForceUntil) {
					state.Quota.NextRecoverAt = auth.credQuotaForceUntil
					state.UpdatedAt = now
					changed = true
				}
				if state.NextRetryAfter.After(effectiveOuter) {
					state.NextRetryAfter = effectiveOuter
					state.UpdatedAt = now
					changed = true
				}
				continue
			}
			if shadow := state.credentialQuotaShadow; shadow != nil {
				if keptShadow, _ := clampStateToForceDeadline(shadow, now); keptShadow {
					preservedSeq := shadow.cooldownRecordedSeq
					prevState := state.cloneShallow()
					*state = *shadow.cloneShallow()
					state.cooldownRecordedSeq = preservedSeq
					preserveModelStateRecoveryWatermarks(state, prevState)
					state.credentialQuotaPropagated = false
					state.credentialQuotaShadow = nil
					state.UpdatedAt = now
					changed = true
					continue
				}
			}
		} else if keptModel, mutatedModel := clampStateToForceDeadline(state, now); keptModel {
			if mutatedModel {
				state.UpdatedAt = now
				changed = true
			}
			continue
		}
		if state.Unavailable || !state.NextRetryAfter.IsZero() || state.Quota.Exceeded || !state.Quota.NextRecoverAt.IsZero() || state.credentialQuotaShadow != nil || state.credentialQuotaPropagated || !state.forceCooldownUntil.IsZero() {
			state.Unavailable = false
			state.NextRetryAfter = time.Time{}
			applyCooldownFields(&state.Quota, QuotaState{})
			state.cooldownRecordedSeq = 0
			state.quotaRecordedSeq = 0
			state.forceCooldownUntil = time.Time{}
			state.quotaForceCooldownUntil = time.Time{}
			state.nonQuotaCooldownUntil = time.Time{}
			state.nonCapacityCooldownUntil = time.Time{}
			state.nonAuthNonQuotaCooldownUntil = time.Time{}
			state.nonAuthNonCapacityCooldownUntil = time.Time{}
			state.transientNotFoundUntil = time.Time{}
			state.nonTransientNotFoundUntil = time.Time{}
			state.nonTransientNotFoundError = nil
			state.credentialQuotaShadow = nil
			state.credentialQuotaPropagated = false
			state.UpdatedAt = now
			changed = true
		}
	}

	if !keepCredQuotaForce {
		auth.credQuotaForceUntil = time.Time{}
	}
	if !keepAuthLevelForce {
		auth.forceCooldownUntil = time.Time{}
		auth.quotaForceCooldownUntil = time.Time{}
	}
	if !auth.credentialRetryAfter.IsZero() || !auth.authCredentialRebindUntil.IsZero() || !auth.nonAuthCredentialRetryAfter.IsZero() || !auth.nonAuthCredentialRebindUntil.IsZero() {
		auth.credentialRetryAfter = time.Time{}
		auth.authCredentialRebindUntil = time.Time{}
		auth.nonAuthCredentialRetryAfter = time.Time{}
		auth.nonAuthCredentialLastError = nil
		auth.nonAuthCredentialRebindUntil = time.Time{}
		changed = true
	}
	if !keepAuthLevelForce && !auth.nonQuotaCooldownUntil.IsZero() {
		auth.nonQuotaCooldownUntil = time.Time{}
	}
	if !keepAuthLevelForce {
		auth.transientNotFoundUntil = time.Time{}
		auth.nonTransientNotFoundUntil = time.Time{}
		auth.nonTransientNotFoundError = nil
	}

	prevUnavailable := auth.Unavailable
	prevNextRetry := auth.NextRetryAfter
	prevQuota := cooldownFieldsOf(auth.Quota)
	if !keepCredQuotaForce {
		auth.Unavailable = false
		auth.NextRetryAfter = time.Time{}
		applyCooldownFields(&auth.Quota, QuotaState{})
		auth.quotaRecordedSeq = 0
		if !keepAuthLevelForce {
			auth.cooldownRecordedSeq = 0
		}
		updateAggregatedAvailability(auth, now)
	}
	if keepAuthLevelForce {
		auth.Unavailable = true
		if savedAuthNextRetry.After(auth.NextRetryAfter) {
			auth.NextRetryAfter = savedAuthNextRetry
		}
		if !keepCredQuotaForce && savedAuthQuota.Exceeded && savedAuthQuota.NextRecoverAt.After(now) && !auth.Quota.NextRecoverAt.After(savedAuthQuota.NextRecoverAt) {
			applyCooldownFields(&auth.Quota, savedAuthQuota)
		}
	}
	if auth.Unavailable != prevUnavailable || !auth.NextRetryAfter.Equal(prevNextRetry) || !cooldownQuotaEqual(cooldownFieldsOf(auth.Quota), prevQuota) {
		changed = true
	}
	if changed {
		auth.Generation++
		auth.UpdatedAt = now
	}
	return changed
}

func clearCooldownStateForAuth(auth *Auth, now time.Time) bool {
	if auth == nil {
		return false
	}
	if hasUnauthorizedAuthFailure(auth) {
		return false
	}
	isDisabled := auth.Disabled || auth.Status == StatusDisabled
	changed := false
	auth.forceCooldownUntil = time.Time{}
	auth.quotaForceCooldownUntil = time.Time{}
	auth.credQuotaForceUntil = time.Time{}
	auth.credentialRetryAfter = time.Time{}
	auth.authCredentialRebindUntil = time.Time{}
	auth.nonAuthCredentialRetryAfter = time.Time{}
	auth.nonAuthCredentialLastError = nil
	auth.nonAuthCredentialRebindUntil = time.Time{}
	auth.nonQuotaCooldownUntil = time.Time{}
	auth.transientNotFoundUntil = time.Time{}
	auth.nonTransientNotFoundUntil = time.Time{}
	auth.nonTransientNotFoundError = nil
	auth.cooldownRecordedSeq = 0
	auth.quotaRecordedSeq = 0
	if isDisabled {
		if !auth.NextRetryAfter.IsZero() || auth.Quota.Exceeded || !auth.Quota.NextRecoverAt.IsZero() {
			auth.NextRetryAfter = time.Time{}
			applyCooldownFields(&auth.Quota, QuotaState{})
			auth.UpdatedAt = now
			changed = true
		}
	} else if auth.Unavailable || !auth.NextRetryAfter.IsZero() || auth.Quota.Exceeded || !auth.Quota.NextRecoverAt.IsZero() {
		auth.Unavailable = false
		auth.NextRetryAfter = time.Time{}
		applyCooldownFields(&auth.Quota, QuotaState{})
		auth.UpdatedAt = now
		changed = true
	}
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		state.forceCooldownUntil = time.Time{}
		state.quotaForceCooldownUntil = time.Time{}
		state.nonQuotaCooldownUntil = time.Time{}
		state.nonCapacityCooldownUntil = time.Time{}
		state.nonAuthNonQuotaCooldownUntil = time.Time{}
		state.nonAuthNonCapacityCooldownUntil = time.Time{}
		state.transientNotFoundUntil = time.Time{}
		state.nonTransientNotFoundUntil = time.Time{}
		state.nonTransientNotFoundError = nil
		state.cooldownRecordedSeq = 0
		state.quotaRecordedSeq = 0
		if state.Status == StatusDisabled {
			if !state.NextRetryAfter.IsZero() || state.Quota.Exceeded || !state.Quota.NextRecoverAt.IsZero() || state.credentialQuotaShadow != nil || state.credentialQuotaPropagated {
				state.NextRetryAfter = time.Time{}
				applyCooldownFields(&state.Quota, QuotaState{})
				state.credentialQuotaShadow = nil
				state.credentialQuotaPropagated = false
				state.UpdatedAt = now
				changed = true
			}
		} else if state.Unavailable || !state.NextRetryAfter.IsZero() || state.Quota.Exceeded || !state.Quota.NextRecoverAt.IsZero() || state.credentialQuotaShadow != nil || state.credentialQuotaPropagated {
			state.Unavailable = false
			state.NextRetryAfter = time.Time{}
			applyCooldownFields(&state.Quota, QuotaState{})
			state.credentialQuotaShadow = nil
			state.credentialQuotaPropagated = false
			state.UpdatedAt = now
			changed = true
		}
	}
	if len(auth.ModelStates) > 0 {
		updateAggregatedAvailability(auth, now)
	}
	if changed {
		auth.Generation++
		auth.UpdatedAt = now
	}
	return changed
}

func dedupeStrings(values []string) []string {
	if len(values) < 2 {
		return values
	}
	seen := make(map[string]struct{}, len(values))
	out := values[:0]
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// ResetQuota clears quota/cooldown state for an auth and resumes registry routing.
func (m *Manager) ResetQuota(ctx context.Context, authID string) (*Auth, []string, error) {
	if m == nil {
		return nil, nil, nil
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return nil, nil, fmt.Errorf("auth id is required")
	}

	now := time.Now()
	var snapshot *Auth
	models := make([]string, 0)
	registeredModels := modelsForRegisteredAuth(authID)
	cooldownStateChanged := false

	releaseMutation := m.lockAuthMutation(authID)
	defer releaseMutation()
	m.mu.Lock()
	auth, ok := m.auths[authID]
	if !ok || auth == nil {
		m.mu.Unlock()
		return nil, nil, nil
	}

	var cooldownRecordsBefore []CooldownStateRecord
	trackCooldownState := m.cooldownStore != nil
	if trackCooldownState {
		cooldownRecordsBefore = m.cooldownStateRecordsForAuthLocked(auth, now)
	}

	ResetCredentialQuota(auth, nil, now)
	resetSeq := m.currentExecutionSeq()
	if now.After(auth.QuotaResetAt) {
		auth.QuotaResetAt = now
	}
	if now.After(auth.FullQuotaResetAt) {
		auth.FullQuotaResetAt = now
	}
	if resetSeq > 0 && resetSeq > auth.quotaResetSeq {
		auth.quotaResetSeq = resetSeq
	}
	if resetSeq > 0 && resetSeq > auth.fullQuotaResetSeq {
		auth.fullQuotaResetSeq = resetSeq
	}
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		if resetSeq > 0 && resetSeq > state.quotaResetSeq {
			state.quotaResetSeq = resetSeq
		}
		if now.After(state.QuotaResetFenceAt) {
			state.QuotaResetFenceAt = now
		}
	}
	if group := accountGroupKey(auth); group != "" {
		m.resetAccountGroupQuotaLocked(group, resetSeq, now)
	}
	// The management callback lists the models reconciled by the account reset,
	// including siblings that only carried the propagated account quota.
	for key := range auth.ModelStates {
		if strings.TrimSpace(key) != "" {
			models = append(models, key)
		}
	}
	sort.Strings(models)
	if len(models) == 0 {
		models = registeredModels
	}
	models = dedupeStrings(models)
	auth.Generation++
	auth.UpdatedAt = now
	adopted, adoptedCooldown, errPersist := m.persistLockedWithAdoption(WithCodexDiskOuterProtection(ctx), auth)
	snapshot = auth.Clone()
	if trackCooldownState {
		cooldownRecordsAfter := m.cooldownStateRecordsForAuthLocked(auth, now)
		cooldownStateChanged = adoptedCooldown || !cooldownStateRecordsEqual(cooldownRecordsBefore, cooldownRecordsAfter)
	} else if adoptedCooldown {
		cooldownStateChanged = true
	}
	m.mu.Unlock()
	releaseMutation()
	if adopted {
		m.queueRefreshReschedule(authID)
	}

	defer func() {
		if cooldownStateChanged {
			m.persistCooldownStates(context.Background())
		}
	}()

	supportedModels, regEpoch := registry.GetGlobalRegistry().GetModelsAndEpochForClient(authID)
	projections := make([]registry.ClientModelProjection, 0, len(supportedModels))
	for _, sm := range supportedModels {
		if sm == nil || strings.TrimSpace(sm.ID) == "" {
			continue
		}
		projections = append(projections, m.clientModelProjectionForAuth(snapshot, sm.ID, now))
	}
	if snapshot != nil {
		registry.GetGlobalRegistry().ApplyClientModelProjections(authID, regEpoch, snapshot.Generation, projections)
	}
	if m.scheduler != nil && snapshot != nil {
		m.scheduler.upsertAuth(snapshot)
	}
	if snapshot != nil && accountGroupKey(snapshot) != "" {
		m.resetAccountGroupSiblingQuotas(ctx, snapshot, resetSeq, now)
	}
	if errPersist != nil {
		return nil, nil, errPersist
	}
	return snapshot, models, nil
}

func modelsForRegisteredAuth(authID string) []string {
	supportedModels := registry.GetGlobalRegistry().GetModelsForClient(authID)
	models := make([]string, 0, len(supportedModels))
	for _, supportedModel := range supportedModels {
		if supportedModel == nil || strings.TrimSpace(supportedModel.ID) == "" {
			continue
		}
		models = append(models, canonicalModelKey(supportedModel.ID))
	}
	return models
}

func (m *Manager) persistCooldownStates(ctx context.Context) {
	if m == nil {
		return
	}
	m.configCooldownMu.Lock()
	defer m.configCooldownMu.Unlock()
	m.persistCooldownStatesLocked(ctx)
}

func (m *Manager) persistCooldownStatesLocked(ctx context.Context) {
	m.mu.RLock()
	store := m.cooldownStore
	m.mu.RUnlock()
	if m.persistCooldownStatesToLocked(ctx, store) {
		m.mu.Lock()
		if m.pendingCooldownStateStore == store {
			m.pendingCooldownStateStore = nil
		}
		m.mu.Unlock()
	}
}

func (m *Manager) persistCooldownStatesToLocked(ctx context.Context, store CooldownStateStore) bool {
	if m == nil || store == nil {
		return true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	records := m.cooldownStateRecordsSnapshot()
	if errSave := store.Save(ctx, records); errSave != nil {
		logEntryWithRequestID(ctx).Warnf("failed to persist cooldown state: %v", errSave)
		return false
	}
	return ctx.Err() == nil
}

func (m *Manager) cooldownStateRecordsSnapshot() []CooldownStateRecord {
	now := time.Now()
	records := make([]CooldownStateRecord, 0)

	m.mu.RLock()
	for _, auth := range m.auths {
		records = append(records, m.cooldownStateRecordsForAuthLocked(auth, now)...)
	}
	m.mu.RUnlock()

	sort.Slice(records, func(i, j int) bool {
		if records[i].Provider != records[j].Provider {
			return records[i].Provider < records[j].Provider
		}
		if records[i].AuthID != records[j].AuthID {
			return records[i].AuthID < records[j].AuthID
		}
		return records[i].Model < records[j].Model
	})
	return records
}

func (m *Manager) cooldownStateRecordsForAuthLocked(auth *Auth, now time.Time) []CooldownStateRecord {
	return CredentialCooldowns(auth, now, m.cooldownDisabledForAuth(auth))
}

func cooldownStateRecordsEqual(a, b []CooldownStateRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !cooldownStateRecordEqual(a[i], b[i]) ||
			!a[i].QuotaObservedAt.Equal(b[i].QuotaObservedAt) ||
			!a[i].QuotaResetAt.Equal(b[i].QuotaResetAt) ||
			!a[i].QuotaResetFenceAt.Equal(b[i].QuotaResetFenceAt) ||
			!a[i].FullQuotaResetAt.Equal(b[i].FullQuotaResetAt) ||
			!cooldownIndependentQuotaWatermarksEqual(a[i].IndependentState, b[i].IndependentState) {
			return false
		}
	}
	return true
}

func cooldownIndependentQuotaWatermarksEqual(a, b *ModelState) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.QuotaObservedAt.Equal(b.QuotaObservedAt) &&
		a.QuotaResetAt.Equal(b.QuotaResetAt) &&
		a.QuotaResetFenceAt.Equal(b.QuotaResetFenceAt)
}

func cooldownStateRecordEqual(a, b CooldownStateRecord) bool {
	if a.CredentialQuotaPropagated != b.CredentialQuotaPropagated || !equalFailureObservation(a.NonQuota, b.NonQuota) {
		return false
	}
	if a.Provider != b.Provider ||
		a.AuthID != b.AuthID ||
		a.AuthFile != b.AuthFile ||
		a.Model != b.Model ||
		a.Status != b.Status ||
		a.Reason != b.Reason ||
		!a.NextRetryAfter.Equal(b.NextRetryAfter) ||
		!a.UpdatedAt.Equal(b.UpdatedAt) ||
		!cooldownQuotaEqual(a.Quota, b.Quota) {
		return false
	}
	if !cooldownErrorEqual(a.LastError, b.LastError) {
		return false
	}
	if a.ForceCooldownEvaluated != b.ForceCooldownEvaluated ||
		!a.ForceCooldownUntil.Equal(b.ForceCooldownUntil) ||
		!a.CredQuotaForceCooldownUntil.Equal(b.CredQuotaForceCooldownUntil) ||
		!a.IndependentForceCooldownUntil.Equal(b.IndependentForceCooldownUntil) ||
		!a.CredentialRetryAfter.Equal(b.CredentialRetryAfter) ||
		!a.AuthCredentialRebindUntil.Equal(b.AuthCredentialRebindUntil) ||
		a.NonAuthCredentialRetryEvaluated != b.NonAuthCredentialRetryEvaluated ||
		!a.NonAuthCredentialRetryAfter.Equal(b.NonAuthCredentialRetryAfter) ||
		!cooldownErrorEqual(a.NonAuthCredentialLastError, b.NonAuthCredentialLastError) ||
		!a.NonAuthCredentialRebindUntil.Equal(b.NonAuthCredentialRebindUntil) ||
		!a.TransientNotFoundUntil.Equal(b.TransientNotFoundUntil) ||
		!a.IndependentTransientNotFoundUntil.Equal(b.IndependentTransientNotFoundUntil) ||
		!a.NonTransientNotFoundUntil.Equal(b.NonTransientNotFoundUntil) ||
		!cooldownErrorEqual(a.NonTransientNotFoundError, b.NonTransientNotFoundError) ||
		!a.IndependentNonTransientNotFoundUntil.Equal(b.IndependentNonTransientNotFoundUntil) ||
		!cooldownErrorEqual(a.IndependentNonTransientNotFoundError, b.IndependentNonTransientNotFoundError) {
		return false
	}
	if !maps.Equal(a.CooldownSignals, b.CooldownSignals) || !maps.Equal(a.IndependentCooldownSignals, b.IndependentCooldownSignals) {
		return false
	}
	return cooldownIndependentStateEqual(a.IndependentState, b.IndependentState)
}

func cooldownIndependentStateEqual(a, b *ModelState) bool {
	if a == nil || b == nil {
		return a == b
	}
	return equalFailureObservation(a.NonQuota, b.NonQuota) && a.Status == b.Status &&
		a.StatusMessage == b.StatusMessage &&
		a.Unavailable == b.Unavailable &&
		a.NextRetryAfter.Equal(b.NextRetryAfter) &&
		a.UpdatedAt.Equal(b.UpdatedAt) &&
		cooldownQuotaEqual(a.Quota, b.Quota) &&
		cooldownErrorEqual(a.LastError, b.LastError)
}

func cooldownQuotaEqual(a, b QuotaState) bool {
	return a.Exceeded == b.Exceeded &&
		a.Reason == b.Reason &&
		a.BackoffLevel == b.BackoffLevel &&
		a.NextRecoverAt.Equal(b.NextRecoverAt)
}

func cooldownErrorEqual(a, b *Error) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Code == b.Code &&
		a.Message == b.Message &&
		a.Retryable == b.Retryable &&
		a.HTTPStatus == b.HTTPStatus &&
		maps.Equal(a.Metadata, b.Metadata)
}

func authCooldownStateRecord(auth *Auth, now time.Time) (CooldownStateRecord, bool) {
	if auth == nil || !auth.Unavailable {
		return CooldownStateRecord{}, false
	}
	var authForceUntil time.Time
	if u := effectiveAuthForceUntil(auth); u.After(now) {
		authForceUntil = u
	}
	var credentialRetryAfter time.Time
	if !auth.credentialRetryAfter.IsZero() && auth.credentialRetryAfter.After(now) {
		credentialRetryAfter = auth.credentialRetryAfter
	}
	var authCredentialRebindUntil time.Time
	if !auth.authCredentialRebindUntil.IsZero() && auth.authCredentialRebindUntil.After(now) {
		authCredentialRebindUntil = auth.authCredentialRebindUntil
	}
	var nonAuthCredentialRetryAfter time.Time
	var nonAuthCredentialLastError *Error
	if !auth.nonAuthCredentialRetryAfter.IsZero() && auth.nonAuthCredentialRetryAfter.After(now) {
		nonAuthCredentialRetryAfter = auth.nonAuthCredentialRetryAfter
		nonAuthCredentialLastError = cloneError(auth.nonAuthCredentialLastError)
	}
	var nonAuthCredentialRebindUntil time.Time
	if !auth.nonAuthCredentialRebindUntil.IsZero() && auth.nonAuthCredentialRebindUntil.After(now) {
		nonAuthCredentialRebindUntil = auth.nonAuthCredentialRebindUntil
	}
	effectiveNextRetry := auth.NextRetryAfter
	if auth.Quota.Exceeded && auth.Quota.NextRecoverAt.After(effectiveNextRetry) {
		effectiveNextRetry = auth.Quota.NextRecoverAt
	}
	if authForceUntil.After(effectiveNextRetry) {
		effectiveNextRetry = authForceUntil
	}
	if credentialRetryAfter.After(effectiveNextRetry) {
		effectiveNextRetry = credentialRetryAfter
	}
	if effectiveNextRetry.IsZero() || !effectiveNextRetry.After(now) {
		return CooldownStateRecord{}, false
	}
	var cooldownSignals map[string]string
	if auth.Quota.Exceeded && auth.Quota.NextRecoverAt.After(now) && !effectiveNextRetry.After(auth.Quota.NextRecoverAt) {
		cooldownSignals = sanitizePersistedClaudeCooldownSignals(auth.Quota.cooldownSignals)
	}
	var credQuotaForceUntil time.Time
	if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
		if u := effectiveCredQuotaForceUntil(auth); u.After(now) {
			credQuotaForceUntil = u
		}
	}
	var authQuotaForceUntil time.Time
	if auth.quotaForceCooldownUntil.After(now) {
		authQuotaForceUntil = auth.quotaForceCooldownUntil
	}
	var nonQuotaUntil time.Time
	if auth.nonQuotaCooldownUntil.After(now) {
		nonQuotaUntil = auth.nonQuotaCooldownUntil
	}
	var transientNotFoundUntil time.Time
	if auth.transientNotFoundUntil.After(now) {
		transientNotFoundUntil = auth.transientNotFoundUntil
	}
	var nonTransientNotFoundUntil time.Time
	var nonTransientNotFoundErr *Error
	if auth.nonTransientNotFoundUntil.After(now) {
		nonTransientNotFoundUntil = auth.nonTransientNotFoundUntil
		nonTransientNotFoundErr = cloneError(auth.nonTransientNotFoundError)
	}
	if executorKeyFromAuth(auth) == "antigravity" && len(auth.ModelStates) > 0 {
		var (
			anyTransientModel                 bool
			allModelsHaveNonQuotaNonTransient = true
			minModelNonQuotaNonTransient      time.Time
			minModelNonQuotaNonTransientErr   *Error
		)
		for _, st := range auth.ModelStates {
			if st == nil {
				continue
			}
			if st.transientNotFoundUntil.After(now) {
				anyTransientModel = true
				if st.transientNotFoundUntil.After(transientNotFoundUntil) {
					transientNotFoundUntil = st.transientNotFoundUntil
				}
			}
			var modelNonQuotaNonTransient time.Time
			var modelNonQuotaNonTransientErr *Error
			if st.nonTransientNotFoundUntil.After(now) {
				modelNonQuotaNonTransient = st.nonTransientNotFoundUntil
				modelNonQuotaNonTransientErr = st.nonTransientNotFoundError
			}
			if u := effectiveModelForceUntil(st); u.After(modelNonQuotaNonTransient) && !st.quotaForceCooldownUntil.Equal(u) {
				modelNonQuotaNonTransient = u
			}
			if !modelNonQuotaNonTransient.After(now) {
				allModelsHaveNonQuotaNonTransient = false
			} else if minModelNonQuotaNonTransient.IsZero() || modelNonQuotaNonTransient.Before(minModelNonQuotaNonTransient) {
				minModelNonQuotaNonTransient = modelNonQuotaNonTransient
				minModelNonQuotaNonTransientErr = modelNonQuotaNonTransientErr
			}
		}
		if anyTransientModel && allModelsHaveNonQuotaNonTransient && minModelNonQuotaNonTransient.After(now) && minModelNonQuotaNonTransient.After(nonTransientNotFoundUntil) {
			nonTransientNotFoundUntil = minModelNonQuotaNonTransient
			nonTransientNotFoundErr = cloneError(minModelNonQuotaNonTransientErr)
		}
	}
	return CooldownStateRecord{
		Provider:                        strings.TrimSpace(auth.Provider),
		AuthID:                          auth.ID,
		AuthFile:                        cooldownAuthFile(auth),
		Status:                          "cooling",
		NextRetryAfter:                  effectiveNextRetry,
		Reason:                          cooldownReason(auth.StatusMessage, auth.Quota, auth.LastError),
		Quota:                           cooldownFieldsOf(auth.Quota),
		LastError:                       cloneError(auth.LastError),
		UpdatedAt:                       auth.UpdatedAt,
		QuotaObservedAt:                 auth.QuotaObservedAt,
		QuotaResetAt:                    auth.QuotaResetAt,
		FullQuotaResetAt:                auth.FullQuotaResetAt,
		CooldownSignals:                 cooldownSignals,
		ForceCooldownUntil:              authForceUntil,
		QuotaForceCooldownUntil:         authQuotaForceUntil,
		CredQuotaForceCooldownUntil:     credQuotaForceUntil,
		ForceCooldownEvaluated:          true,
		CredentialRetryAfter:            credentialRetryAfter,
		AuthCredentialRebindUntil:       authCredentialRebindUntil,
		NonAuthCredentialRetryAfter:     nonAuthCredentialRetryAfter,
		NonAuthCredentialLastError:      nonAuthCredentialLastError,
		NonAuthCredentialRebindUntil:    nonAuthCredentialRebindUntil,
		NonAuthCredentialRetryEvaluated: true,
		NonQuotaCooldownUntil:           nonQuotaUntil,
		TransientNotFoundUntil:          transientNotFoundUntil,
		NonTransientNotFoundUntil:       nonTransientNotFoundUntil,
		NonTransientNotFoundError:       nonTransientNotFoundErr,
	}, true
}

func modelCooldownStateRecord(auth *Auth, model string, state *ModelState, now time.Time) (CooldownStateRecord, bool) {
	model = strings.TrimSpace(model)
	if auth == nil || state == nil || model == "" || !state.Unavailable || state.NextRetryAfter.IsZero() || !state.NextRetryAfter.After(now) {
		return CooldownStateRecord{}, false
	}
	var cooldownSignals map[string]string
	liveCredentialWrap := auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)
	expiredCredentialWrap := (state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota") && !liveCredentialWrap
	if !expiredCredentialWrap && state.Quota.Exceeded && state.Quota.NextRecoverAt.After(now) &&
		(state.Quota.Reason == "credential_quota" || !state.NextRetryAfter.After(state.Quota.NextRecoverAt)) {
		cooldownSignals = sanitizePersistedClaudeCooldownSignals(state.Quota.cooldownSignals)
	}
	var outerForceUntil time.Time
	if liveCredentialWrap {
		if u := effectiveCredQuotaForceUntil(auth); u.After(now) {
			outerForceUntil = u
		}
	} else if u := effectiveModelForceUntil(state); u.After(now) {
		outerForceUntil = u
	}
	var modelQuotaForceUntil time.Time
	if !liveCredentialWrap && state.quotaForceCooldownUntil.After(now) {
		modelQuotaForceUntil = state.quotaForceCooldownUntil
	}
	var modelNonQuotaUntil time.Time
	if state.nonQuotaCooldownUntil.After(now) {
		modelNonQuotaUntil = state.nonQuotaCooldownUntil
	}
	var modelNonCapacityUntil time.Time
	if state.nonCapacityCooldownUntil.After(now) {
		modelNonCapacityUntil = state.nonCapacityCooldownUntil
	}
	var modelNonAuthNonQuotaUntil time.Time
	if state.nonAuthNonQuotaCooldownUntil.After(now) {
		modelNonAuthNonQuotaUntil = state.nonAuthNonQuotaCooldownUntil
	}
	var modelNonAuthNonCapacityUntil time.Time
	if state.nonAuthNonCapacityCooldownUntil.After(now) {
		modelNonAuthNonCapacityUntil = state.nonAuthNonCapacityCooldownUntil
	}
	var modelTransientNotFoundUntil time.Time
	if state.transientNotFoundUntil.After(now) {
		modelTransientNotFoundUntil = state.transientNotFoundUntil
	}
	var modelNonTransientNotFoundUntil time.Time
	var modelNonTransientNotFoundErr *Error
	if state.nonTransientNotFoundUntil.After(now) {
		modelNonTransientNotFoundUntil = state.nonTransientNotFoundUntil
		modelNonTransientNotFoundErr = cloneError(state.nonTransientNotFoundError)
	}
	record := CooldownStateRecord{
		Provider:                        strings.TrimSpace(auth.Provider),
		AuthID:                          auth.ID,
		AuthFile:                        cooldownAuthFile(auth),
		Model:                           model,
		Status:                          "cooling",
		NextRetryAfter:                  state.NextRetryAfter,
		Reason:                          cooldownReason(state.StatusMessage, state.Quota, state.LastError),
		Quota:                           cooldownFieldsOf(state.Quota),
		LastError:                       cloneError(state.LastError),
		UpdatedAt:                       laterTime(state.UpdatedAt, state.AccountEventAt),
		ModelExecutedAt:                 state.UpdatedAt,
		AccountEventAt:                  state.AccountEventAt,
		LastObservedAt:                  state.LastObservedAt,
		QuotaObservedAt:                 state.QuotaObservedAt,
		QuotaResetAt:                    state.QuotaResetAt,
		QuotaResetFenceAt:               state.QuotaResetFenceAt,
		NonQuota:                        state.NonQuota.clone(),
		CooldownSignals:                 cooldownSignals,
		ForceCooldownUntil:              outerForceUntil,
		QuotaForceCooldownUntil:         modelQuotaForceUntil,
		ForceCooldownEvaluated:          true,
		NonQuotaCooldownUntil:           modelNonQuotaUntil,
		NonCapacityCooldownUntil:        modelNonCapacityUntil,
		NonAuthNonQuotaCooldownUntil:    modelNonAuthNonQuotaUntil,
		NonAuthNonCapacityCooldownUntil: modelNonAuthNonCapacityUntil,
		TransientNotFoundUntil:          modelTransientNotFoundUntil,
		NonTransientNotFoundUntil:       modelNonTransientNotFoundUntil,
		NonTransientNotFoundError:       modelNonTransientNotFoundErr,
	}
	if state.credentialQuotaShadow != nil {
		record.IndependentState = state.credentialQuotaShadow.cloneShallow()
		if u := effectiveModelForceUntil(state.credentialQuotaShadow); u.After(now) {
			record.IndependentForceCooldownUntil = u
		}
		if state.credentialQuotaShadow.quotaForceCooldownUntil.After(now) {
			record.IndependentQuotaForceCooldownUntil = state.credentialQuotaShadow.quotaForceCooldownUntil
		}
		if state.credentialQuotaShadow.nonQuotaCooldownUntil.After(now) {
			record.IndependentNonQuotaCooldownUntil = state.credentialQuotaShadow.nonQuotaCooldownUntil
		}
		if state.credentialQuotaShadow.nonCapacityCooldownUntil.After(now) {
			record.IndependentNonCapacityCooldownUntil = state.credentialQuotaShadow.nonCapacityCooldownUntil
		}
		if state.credentialQuotaShadow.nonAuthNonQuotaCooldownUntil.After(now) {
			record.IndependentNonAuthNonQuotaCooldownUntil = state.credentialQuotaShadow.nonAuthNonQuotaCooldownUntil
		}
		if state.credentialQuotaShadow.nonAuthNonCapacityCooldownUntil.After(now) {
			record.IndependentNonAuthNonCapacityCooldownUntil = state.credentialQuotaShadow.nonAuthNonCapacityCooldownUntil
		}
		if state.credentialQuotaShadow.transientNotFoundUntil.After(now) {
			record.IndependentTransientNotFoundUntil = state.credentialQuotaShadow.transientNotFoundUntil
		}
		if state.credentialQuotaShadow.nonTransientNotFoundUntil.After(now) {
			record.IndependentNonTransientNotFoundUntil = state.credentialQuotaShadow.nonTransientNotFoundUntil
			record.IndependentNonTransientNotFoundError = cloneError(state.credentialQuotaShadow.nonTransientNotFoundError)
		}
		if state.credentialQuotaShadow.Quota.Exceeded && state.credentialQuotaShadow.Quota.NextRecoverAt.After(now) &&
			!state.credentialQuotaShadow.NextRetryAfter.After(state.credentialQuotaShadow.Quota.NextRecoverAt) {
			record.IndependentCooldownSignals = sanitizePersistedClaudeCooldownSignals(state.credentialQuotaShadow.Quota.cooldownSignals)
		}
	}
	record.CredentialQuotaPropagated = state.credentialQuotaPropagated
	return record, true
}

func cooldownReason(statusMessage string, quota QuotaState, lastErr *Error) string {
	if reason := strings.TrimSpace(quota.Reason); reason != "" {
		return reason
	}
	if statusMessage = strings.TrimSpace(statusMessage); statusMessage != "" {
		return statusMessage
	}
	if lastErr != nil {
		if code := strings.TrimSpace(lastErr.Code); code != "" {
			return code
		}
		if message := strings.TrimSpace(lastErr.Message); message != "" {
			return message
		}
	}
	return ""
}

// nextExecutionSeq stamps a new upstream dispatch with the next monotonic
// execution sequence. The stamp travels on the execution's Result so that
// MarkResult can order the execution against cooldowns recorded meanwhile.
// NextExecutionSeq allocates the next monotonic execution sequence number for
// ordering concurrent MarkResult updates against newly recorded cooldowns.
func (m *Manager) NextExecutionSeq() uint64 {
	return m.nextExecutionSeq()
}

func (m *Manager) nextExecutionSeq() uint64 {
	if m == nil {
		return 0
	}
	return m.executionSeq.Add(1)
}

// currentExecutionSeq returns the latest execution sequence issued so far.
// Capturing it as the cooldown watermark when a cooldown is recorded marks
// every execution dispatched up to that moment as predating the cooldown.
func (m *Manager) currentExecutionSeq() uint64 {
	if m == nil {
		return 0
	}
	return m.executionSeq.Load()
}

// isStaleExecutionResult reports whether an execution result originated from a superseded
// credential version or an earlier registration epoch than the currently active auth.
func isStaleExecutionResult(result Result, current *Auth) bool {
	if current == nil {
		return false
	}
	if result.OperatorVerify {
		if result.RegistrationEpoch > 0 && current.RegistrationEpoch != result.RegistrationEpoch {
			return true
		}
		if (result.CredentialVersion > 0 || current.CredentialVersion > 1) && current.CredentialVersion != result.CredentialVersion {
			return true
		}
	}
	staleEpoch := result.RegistrationEpoch > 0 && result.RegistrationEpoch < current.RegistrationEpoch
	if staleEpoch {
		return true
	}
	staleVersion := result.CredentialVersion < current.CredentialVersion && (result.CredentialVersion > 0 || current.CredentialVersion > 1)
	if staleVersion && result.Error != nil &&
		(strings.EqualFold(strings.TrimSpace(result.Provider), "antigravity") || strings.EqualFold(strings.TrimSpace(current.Provider), "antigravity")) &&
		isAntigravityValidationRequiredError(result.Error) {
		// An Antigravity account validation challenge applies to the account, so a
		// plain OAuth access-token refresh (same credential, identical refresh token)
		// must not discard the signal. Conversely, a stale-version validation result
		// must only be accepted when both refresh tokens are non-empty and equal, so
		// replacing refresh_token (even if access_token temporarily matches or is
		// empty) never carries an old account's challenge onto the new credential.
		refreshNow := authRefreshToken(current)
		if refreshNow != "" && result.RefreshToken != "" && refreshNow == result.RefreshToken {
			return false
		}
		return true
	}
	if result.AccessToken != "" && authMatchesTokenPartition(current, result.AccessToken) {
		return false
	}
	if isTOSViolationResultError(result.Error) {
		// A service-scoped TOS suspension applies to the account, so a plain OAuth
		// access-token refresh (same credential, refresh token retained) must not
		// discard the terminal signal. A genuine credential replacement under the
		// same auth ID is a different account: an old request's TOS result must
		// not disable the fresh credential. The access token alone cannot tell
		// these apart, so exempt only when the refresh credential proves the same
		// account (identical refresh token) or the result carries no account hint
		// (internal/token-less paths where replacement cannot be detected).
		if result.AccessToken == "" {
			return false
		}
		refreshNow := authRefreshToken(current)
		if refreshNow != "" && result.RefreshToken != "" && refreshNow == result.RefreshToken {
			return false
		}
	}
	return staleVersion
}

// MarkResult records an execution result and notifies hooks.
func (m *Manager) MarkResult(ctx context.Context, result Result) {
	_ = m.markResult(ctx, result)
}

// markResult records an execution result, notifies hooks, and reports whether
// this result marked the credential as InferenceVerified.
func (m *Manager) markResult(ctx context.Context, result Result) bool {
	if result.AuthID == "" {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if antigravityTargetRejected(result) {
		return false
	}
	routedModel := antigravityResultModel(ctx, result)
	if routedModel != "" {
		result.Model = routedModel
	}
	// Do not hand an already reduced result to newly registered consumers.
	snapshot, _ := ctx.Value(streamResultSnapshotKey{}).(*streamResultSnapshot)
	if snapshot != nil {
		// A reentrant callback may reuse ctx for an unrelated result.
		ctx = context.WithValue(ctx, streamResultSnapshotKey{}, nil)
	} else if m != nil {
		if policy := m.ResultPolicy(); policy != nil {
			result = policy.ApplyResultPolicy(ctx, result)
			if result.AuthID == "" {
				return false
			}
		}
	}
	modelKey := canonicalModelKey(result.Model)

	var authSnapshot *Auth
	cooldownStateChanged := false
	scheduleUnauthorizedRefresh := false
	recheckRefresh := false
	terminalAntigravityGrant := false
	releasedCredentialQuota := false
	releasedModelQuota := false
	appliedVerification := false
	adoptedCredentials := false
	wasTOSSkippedBefore := false
	syncedGroupCredQuota := false
	syncedGroupModelQuota := false
	syncedGroupRecoveryFences := false
	clearedGroupCredQuota := false
	staleSynced := false
	now := time.Now()
	// A 401 condemns the access token, except one a -and-cooldown rule matched, an alternate/downscoped token 401, or a non-refreshable terminal 401.
	rejectsToken := rejectsAccessToken(result)

	releaseMutation := m.lockAuthMutation(result.AuthID)
	defer releaseMutation()
	m.mu.Lock()
	if auth, ok := m.auths[result.AuthID]; ok && auth != nil {
		if isStaleExecutionResult(result, auth) {
			staleEpoch := result.RegistrationEpoch > 0 && result.RegistrationEpoch < auth.RegistrationEpoch
			if !staleEpoch && rejectsToken && result.AccessToken != "" {
				if recordRejectedTokenOnAuth(auth, result.AccessToken) {
					auth.Generation++
					auth.UpdatedAt = now
				}
			}
			m.mu.Unlock()
			releaseMutation()
			if !result.stateOnly {
				m.hook.onResult(ctx, result, snapshot)
			}
			m.publishErrorEvent(result, nil)
			return false
		}
		if modelKey == "" && strings.TrimSpace(result.RouteModel) != "" {
			if m != nil {
				modelKey = m.selectionModelKeyForAuth(auth, result.RouteModel)
			}
			if modelKey == "" {
				modelKey = canonicalModelKey(result.RouteModel)
			}
		}
		now = time.Now()
		responseHeaders := internallogging.GetResponseHeaders(ctx)
		var cooldownRecordsBefore []CooldownStateRecord
		trackCooldownState := m.cooldownStore != nil
		if trackCooldownState {
			cooldownRecordsBefore = m.cooldownStateRecordsForAuthLocked(auth, now)
		}
		if m != nil {
			_ = m.migrateAuthAliasModelStatesLocked(auth, nil, now, false)
			if modelKey != "" && (routedModel == "" || modelKey != routedModel) {
				modelKey = m.resolveMarkResultModelKeyLocked(auth, modelKey, result.RouteModel)
			}
		}
		wasTOSSkippedBefore = m.shouldSkipAntigravityTOSRefresh(auth)
		policy := CredentialResultPolicy{DisableCooling: m.cooldownDisabledForAuth(auth), DevinModelLevelCooling: m.devinModelLevelCoolingEnabled(), TransientErrorCooldownSeconds: int(transientErrorCooldownSeconds.Load())}
		scopedResult := result
		scopedResult.CredentialScope = policy.CredentialScopedFailure(auth.Provider, result.Error, result.CredentialScope)
		if normalizeAccountGroupQuotaScope(auth, modelKey, scopedResult) {
			scopedResult.CredentialScope = true
		}
		if !result.Success && !policy.DisableCooling && isAccountGroupQuotaFailure(scopedResult) {
			fenced, fenceApplied, fenceCredScope := m.prepareAccountGroupReporterForQuotaFailureLocked(auth, modelKey, scopedResult, now, policy)
			if fenced {
				m.mu.Unlock()
				releaseMutation()
				if !result.stateOnly {
					m.hook.onResult(ctx, result, snapshot)
				}
				m.publishErrorEvent(result, nil)
				return false
			}
			syncedGroupRecoveryFences = fenceApplied
			clearedGroupCredQuota = fenceCredScope
		}
		var blockedByGroupQuota bool
		if result.Success && !result.SkipQuotaObservation && !policy.DisableCooling &&
			!isAuthDisabled(auth) && !hasUnauthorizedAuthFailure(auth) && accountGroupKey(auth) != "" {
			syncedGroupCredQuota, syncedGroupModelQuota, blockedByGroupQuota = m.syncAccountGroupQuotasForSuccessLocked(auth, modelKey, result, now)
		}
		var effect credentialResultEffect
		if blockedByGroupQuota && result.ExecutionSeq == 0 && result.ObservedAt.IsZero() {
			effect = credentialResultEffect{stale: true, retainedCooldown: true}
		} else {
			effect = applyCredentialResult(ctx, auth, result, modelKey, now, responseHeaders, policy, rejectsToken, m.currentExecutionSeq)
		}
		staleSynced = effect.stale && (syncedGroupCredQuota || syncedGroupModelQuota || syncedGroupRecoveryFences)
		if effect.stale && !staleSynced {
			m.mu.Unlock()
			releaseMutation()
			if !result.stateOnly {
				m.hook.onResult(ctx, result, snapshot)
			}
			m.publishErrorEvent(result, nil)
			return false
		}
		if staleSynced {
			auth.Generation++
		} else {
			if !result.stateOnly {
				auth.recordRecentRequest(now, result.Success)
				if result.Success {
					auth.Success++
				} else {
					auth.Failed++
				}
			}
			scheduleUnauthorizedRefresh, terminalAntigravityGrant = effect.scheduleUnauthorizedRefresh, effect.terminalAntigravityGrant
			releasedCredentialQuota, releasedModelQuota, appliedVerification = effect.releasedCredentialQuota, effect.releasedModelQuota, effect.appliedVerification
			recheckRefresh = effect.recheckRefresh
			result.CredentialScope = effect.credentialScope
			if result.Success && !result.SkipQuotaObservation && !effect.retainedCooldown &&
				!isAuthDisabled(auth) && !hasUnauthorizedAuthFailure(auth) && !policy.DisableCooling && accountGroupKey(auth) != "" {
				recoverySeq := result.ExecutionSeq
				if recoverySeq == 0 {
					recoverySeq = m.currentExecutionSeq()
				}
				if !releasedCredentialQuota && !hasActiveAuthQuotaCooldown(auth, now) &&
					m.hasReleasableAccountGroupPeerCredentialQuotaLocked(auth, result, modelKey, now) {
					stampAccountGroupCredentialRecoveryFence(auth, recoverySeq, result.ObservedAt, result.StartedAt)
					releasedCredentialQuota = true
				}
				if modelKey != "" && !releasedModelQuota && !hasActiveAuthQuotaCooldown(auth, now) {
					existing := existingModelState(auth, modelKey)
					if (existing == nil || existing.Status != StatusDisabled) && !modelStateHasActiveModelQuota(existing, now) &&
						m.hasReleasableAccountGroupPeerModelQuotaLocked(auth, modelKey, result.ExecutionSeq, result.ObservedAt, result.StartedAt, now) {
						stampAccountGroupModelRecoveryFence(auth, modelKey, recoverySeq, result.ObservedAt, result.StartedAt, now)
						releasedModelQuota = true
					}
				}
				if releasedCredentialQuota {
					m.releaseAccountGroupQuotaLocked(accountGroupKey(auth), "", true, result.ExecutionSeq, recoverySeq, result.ObservedAt, result.StartedAt, now)
				}
				if releasedModelQuota && modelKey != "" {
					m.releaseAccountGroupQuotaLocked(accountGroupKey(auth), modelKey, false, result.ExecutionSeq, recoverySeq, result.ObservedAt, result.StartedAt, now)
				}
			}
			if !result.Success && isQuotaCooldownResultError(result.Error) && !policy.DisableCooling &&
				!isAuthDisabled(auth) && !hasUnauthorizedAuthFailure(auth) && accountGroupKey(auth) != "" {
				if cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(auth, modelKey, result.CredentialScope, now); ok {
					m.recordAccountGroupQuotaLocked(accountGroupKey(auth), modelKey, result.CredentialScope, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now)
				}
			}
			if terminalAntigravityGrant {
				m.notifyAuthChangeLocked(auth.ID)
			}
		}
		adopted, adoptedCooldown, _ := m.persistLockedWithAdoption(WithCodexDiskOuterProtection(ctx), auth)
		if adopted {
			adoptedCredentials = true
			recheckRefresh = true
		}
		authSnapshot = auth.Clone()
		if trackCooldownState {
			cooldownRecordsAfter := m.cooldownStateRecordsForAuthLocked(auth, now)
			cooldownStateChanged = adoptedCooldown || !cooldownStateRecordsEqual(cooldownRecordsBefore, cooldownRecordsAfter)
		} else if adoptedCooldown {
			cooldownStateChanged = true
		}
	}
	m.mu.Unlock()
	releaseMutation()
	if authSnapshot != nil && !result.stateOnly && result.Success && !staleSynced {
		recordRemoteUpstreamSuccess(ctx, authSnapshot, result.Provider, result.startedAt, now)
	}
	if m.scheduler != nil && authSnapshot != nil {
		credentialScopedResult := result.CredentialScope || syncedGroupCredQuota || clearedGroupCredQuota || scheduleUnauthorizedRefresh || releasedCredentialQuota || terminalAntigravityGrant || adoptedCredentials
		var targetModels []string
		if !credentialScopedResult && modelKey != "" {
			targetModels = append(targetModels, modelKey)
			if routeKey := canonicalModelKey(result.RouteModel); routeKey != "" && !sameCanonicalModelKey(routeKey, modelKey) {
				targetModels = append(targetModels, routeKey)
			}
		}
		m.scheduler.upsertAuthResult(authSnapshot, targetModels, credentialScopedResult)
	}
	if authSnapshot != nil && cooldownStateChanged {
		m.persistCooldownStates(context.Background())
	}
	if authSnapshot != nil && !result.Success && isQuotaCooldownResultError(result.Error) {
		m.coolAccountGroupSiblings(ctx, authSnapshot, modelKey, result.RouteModel, result.CredentialScope)
	}
	if authSnapshot != nil && releasedCredentialQuota {
		m.releaseAccountGroupSiblingQuota(ctx, authSnapshot, result.ExecutionSeq, result.ObservedAt, result.StartedAt)
	}
	if authSnapshot != nil && releasedModelQuota && modelKey != "" {
		m.releaseAccountGroupSiblingModelQuota(ctx, authSnapshot, modelKey, result.RouteModel, result.ExecutionSeq, result.ObservedAt, result.StartedAt)
	}
	// A newly exhausted Devin credential must join the refresh schedule so
	// quota revalidation can detect early restoration (issue #6690).
	if authSnapshot != nil && (recheckRefresh || wasTOSSkippedBefore || m.shouldSkipAntigravityTOSRefresh(authSnapshot)) {
		m.queueRefreshReschedule(result.AuthID)
	}

	supportedModels, regEpoch := registry.GetGlobalRegistry().GetModelsAndEpochForClient(result.AuthID)
	reg := registry.GetGlobalRegistry()
	projections := make([]registry.ClientModelProjection, 0, len(supportedModels))
	for _, sm := range supportedModels {
		if sm == nil || strings.TrimSpace(sm.ID) == "" {
			continue
		}
		projections = append(projections, m.clientModelProjectionForAuth(authSnapshot, sm.ID, now))
	}
	if authSnapshot != nil && len(projections) > 0 {
		reg.ApplyClientModelProjections(result.AuthID, regEpoch, authSnapshot.Generation, projections)
	}

	if !result.stateOnly {
		m.hook.onResult(ctx, result, snapshot)
	}
	m.publishErrorEvent(result, authSnapshot)
	if snapshot == nil {
		m.updateSessionAffinity(result)
	}
	return appliedVerification
}

type credentialResultEffect struct {
	stale                       bool
	retainedCooldown            bool
	recheckRefresh              bool
	scheduleUnauthorizedRefresh bool
	terminalAntigravityGrant    bool
	releasedCredentialQuota     bool
	releasedModelQuota          bool
	appliedVerification         bool
	credentialScope             bool
}

func preserveModelStateRecoveryWatermarks(dst, src *ModelState) {
	if dst == nil || src == nil {
		return
	}
	if src.availabilityRecoveredSeq > dst.availabilityRecoveredSeq {
		dst.availabilityRecoveredSeq = src.availabilityRecoveredSeq
	}
	if src.quotaResetSeq > dst.quotaResetSeq {
		dst.quotaResetSeq = src.quotaResetSeq
	}
	if src.credentialQuotaWrapResetSeq > dst.credentialQuotaWrapResetSeq {
		dst.credentialQuotaWrapResetSeq = src.credentialQuotaWrapResetSeq
	}
	if src.cooldownExpiredSeq > dst.cooldownExpiredSeq {
		dst.cooldownExpiredSeq = src.cooldownExpiredSeq
	}
	dst.QuotaResetFenceAt = laterTime(dst.QuotaResetFenceAt, src.QuotaResetFenceAt)
}

func resetModelStateExecutionSeqWatermarks(state *ModelState) {
	if state == nil {
		return
	}
	state.cooldownRecordedSeq = 0
	state.quotaRecordedSeq = 0
	state.credentialQuotaWrapSeq = 0
	state.nonQuotaCooldownRecordedSeq = 0
	state.availabilityRecoveredSeq = 0
	state.quotaResetSeq = 0
	state.credentialQuotaWrapResetSeq = 0
	state.cooldownExpiredSeq = 0
	if state.credentialQuotaShadow != nil {
		resetModelStateExecutionSeqWatermarks(state.credentialQuotaShadow)
	}
}

func resetAuthExecutionSeqWatermarks(auth *Auth) {
	if auth == nil {
		return
	}
	auth.cooldownRecordedSeq = 0
	auth.quotaRecordedSeq = 0
	auth.nonQuotaCooldownRecordedSeq = 0
	auth.availabilityRecoveredSeq = 0
	auth.quotaResetSeq = 0
	auth.fullQuotaResetSeq = 0
	auth.cooldownExpiredSeq = 0
	for _, state := range auth.ModelStates {
		resetModelStateExecutionSeqWatermarks(state)
	}
}

func authNonQuotaRecordedSeq(auth *Auth) uint64 {
	if auth == nil {
		return 0
	}
	if auth.quotaRecordedSeq > 0 {
		return auth.nonQuotaCooldownRecordedSeq
	}
	return auth.cooldownRecordedSeq
}

func modelStateNonQuotaRecordedSeq(state *ModelState) uint64 {
	if state == nil {
		return 0
	}
	if state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota" || state.credentialQuotaWrapSeq > 0 {
		seq := state.nonQuotaCooldownRecordedSeq
		if shadowSeq := modelStateNonQuotaRecordedSeq(state.credentialQuotaShadow); shadowSeq > seq {
			seq = shadowSeq
		}
		return seq
	}
	if state.quotaRecordedSeq > 0 {
		return state.nonQuotaCooldownRecordedSeq
	}
	return state.cooldownRecordedSeq
}

func authQuotaWatermarkSeq(auth *Auth) uint64 {
	if auth == nil {
		return 0
	}
	if auth.quotaRecordedSeq > 0 {
		return auth.quotaRecordedSeq
	}
	if auth.nonQuotaCooldownRecordedSeq > 0 {
		return 0
	}
	return auth.cooldownRecordedSeq
}

func modelStateQuotaWatermarkSeq(state *ModelState) uint64 {
	if state == nil {
		return 0
	}
	if state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota" || state.credentialQuotaWrapSeq > 0 {
		seq := max(state.quotaRecordedSeq, state.credentialQuotaWrapSeq)
		if shadow := state.credentialQuotaShadow; shadow != nil && shadow.Quota.Reason != "cloudflare challenge" {
			if shadowSeq := modelStateQuotaWatermarkSeq(shadow); shadowSeq > seq {
				seq = shadowSeq
			}
		}
		if seq == 0 && state.nonQuotaCooldownRecordedSeq == 0 &&
			(state.credentialQuotaShadow == nil || (state.credentialQuotaShadow.nonQuotaCooldownRecordedSeq == 0 && state.credentialQuotaShadow.cooldownRecordedSeq == 0)) {
			return state.cooldownRecordedSeq
		}
		return seq
	}
	if state.quotaRecordedSeq > 0 {
		return state.quotaRecordedSeq
	}
	if state.nonQuotaCooldownRecordedSeq > 0 {
		return 0
	}
	return state.cooldownRecordedSeq
}

func promoteExpiredAuthCooldownWatermarks(auth *Auth, now time.Time) {
	if auth == nil || (auth.cooldownRecordedSeq == 0 && auth.quotaRecordedSeq == 0 && auth.nonQuotaCooldownRecordedSeq == 0) {
		return
	}
	expiredQuota, expiredNonQuota := hasExpiredAuthCooldown(auth, now)
	if expiredQuota {
		quotaSeq := authQuotaWatermarkSeq(auth)
		if quotaSeq > auth.quotaResetSeq {
			auth.quotaResetSeq = quotaSeq
		}
	}
	if expiredNonQuota {
		if nonQuotaSeq := authNonQuotaRecordedSeq(auth); nonQuotaSeq > auth.cooldownExpiredSeq {
			auth.cooldownExpiredSeq = nonQuotaSeq
		}
	}
}

func modelStateHasRecoveryWatermarks(state *ModelState) bool {
	if state == nil {
		return false
	}
	return state.availabilityRecoveredSeq > 0 ||
		state.quotaResetSeq > 0 ||
		state.credentialQuotaWrapResetSeq > 0 ||
		state.cooldownExpiredSeq > 0 ||
		!state.QuotaResetFenceAt.IsZero()
}

func promoteExpiredModelCooldownWatermarks(state *ModelState, now time.Time) {
	if state == nil || (state.cooldownRecordedSeq == 0 && state.nonQuotaCooldownRecordedSeq == 0 && state.credentialQuotaWrapSeq == 0 && state.credentialQuotaShadow == nil) || isUnauthorizedModelState(state) {
		return
	}
	if state.Unavailable && state.NextRetryAfter.After(now) {
		return
	}
	if state.Quota.Exceeded && state.Quota.NextRecoverAt.After(now) {
		return
	}
	if state.credentialQuotaShadow != nil && isModelStateActiveCooldown(state.credentialQuotaShadow, now) {
		return
	}
	if state.Quota.Reason != "cloudflare challenge" && (state.Quota.Exceeded || state.Quota.Reason == "quota" || state.Quota.Reason == "credential_quota" || !state.Quota.NextRecoverAt.IsZero()) {
		if state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota" || state.credentialQuotaWrapSeq > 0 {
			wrapSeq := state.credentialQuotaWrapSeq
			if wrapSeq == 0 && state.nonQuotaCooldownRecordedSeq == 0 &&
				(state.credentialQuotaShadow == nil || (state.credentialQuotaShadow.nonQuotaCooldownRecordedSeq == 0 && state.credentialQuotaShadow.cooldownRecordedSeq == 0)) {
				wrapSeq = state.cooldownRecordedSeq
			}
			if wrapSeq > state.credentialQuotaWrapResetSeq {
				state.credentialQuotaWrapResetSeq = wrapSeq
			}
			if shadow := state.credentialQuotaShadow; shadow != nil && shadow.Quota.Reason != "cloudflare challenge" &&
				(shadow.Quota.Exceeded || shadow.Quota.Reason == "quota" || !shadow.Quota.NextRecoverAt.IsZero()) {
				if shadowQuotaSeq := modelStateQuotaWatermarkSeq(shadow); shadowQuotaSeq > state.quotaResetSeq {
					state.quotaResetSeq = shadowQuotaSeq
				}
			}
		} else if quotaSeq := modelStateQuotaWatermarkSeq(state); quotaSeq > state.quotaResetSeq {
			state.quotaResetSeq = quotaSeq
		}
		_, expiredNonQuota := hasExpiredModelCooldown(nil, state, now)
		if expiredNonQuota {
			if nonQuotaSeq := modelStateNonQuotaRecordedSeq(state); nonQuotaSeq > state.cooldownExpiredSeq {
				state.cooldownExpiredSeq = nonQuotaSeq
			}
		}
		return
	}
	if !state.NextRetryAfter.IsZero() || !state.nonQuotaCooldownUntil.IsZero() || !state.Quota.NextRecoverAt.IsZero() {
		if nonQuotaSeq := modelStateNonQuotaRecordedSeq(state); nonQuotaSeq > state.cooldownExpiredSeq {
			state.cooldownExpiredSeq = nonQuotaSeq
		}
	}
}

func preserveAuthRecoveryWatermarks(dst, src *Auth) {
	if dst == nil || src == nil {
		return
	}
	if src.availabilityRecoveredSeq > dst.availabilityRecoveredSeq {
		dst.availabilityRecoveredSeq = src.availabilityRecoveredSeq
	}
	if src.quotaResetSeq > dst.quotaResetSeq {
		dst.quotaResetSeq = src.quotaResetSeq
	}
	if src.fullQuotaResetSeq > dst.fullQuotaResetSeq {
		dst.fullQuotaResetSeq = src.fullQuotaResetSeq
	}
	if !src.FullQuotaResetAt.IsZero() && src.FullQuotaResetAt.After(dst.FullQuotaResetAt) {
		dst.FullQuotaResetAt = src.FullQuotaResetAt
	}
	if src.cooldownExpiredSeq > dst.cooldownExpiredSeq {
		dst.cooldownExpiredSeq = src.cooldownExpiredSeq
	}
	for model, state := range dst.ModelStates {
		if state == nil {
			continue
		}
		preserveModelStateRecoveryWatermarks(state, src.ModelStates[model])
	}
}

func modelStateHasActiveImpairment(auth *Auth, state *ModelState, now time.Time) bool {
	if state == nil {
		return false
	}
	if hasActiveModelCooldown(auth, state, now) || isUnauthorizedModelState(state) {
		return true
	}
	return state.Unavailable && state.NextRetryAfter.IsZero() && state.Quota.NextRecoverAt.IsZero()
}

func authStateHasActiveImpairment(auth *Auth, now time.Time) bool {
	if auth == nil {
		return false
	}
	if isAuthActiveCooldown(auth, now) ||
		auth.credentialRetryAfter.After(now) ||
		auth.nonAuthCredentialRetryAfter.After(now) ||
		effectiveAuthForceUntil(auth).After(now) {
		return true
	}
	return auth.Unavailable && auth.NextRetryAfter.IsZero() && auth.Quota.NextRecoverAt.IsZero()
}

func isAuthTokenRejectionFailure(result Result) bool {
	if result.Success || result.Error == nil {
		return false
	}
	if rejectsAccessToken(result) {
		return true
	}
	return isInvalidGrantResultError(result.Error) ||
		result.Error.Code == ErrorCodeTerminalUnauthorized ||
		result.Error.Code == antigravityTerminalOAuthGrantCode
}

func isQuotaOrRateLimitFailure(result Result, policy CredentialResultPolicy) bool {
	if result.Success || result.Error == nil {
		return false
	}
	return policy.QuotaFailure(result)
}

func hasActiveModelCooldown(auth *Auth, state *ModelState, now time.Time) bool {
	if state == nil {
		return false
	}
	if state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota" {
		if auth != nil && auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
			return true
		}
		return isModelStateActiveCooldown(state.credentialQuotaShadow, now)
	}
	return isModelStateActiveCooldown(state, now)
}

func hasExpiredModelCooldown(auth *Auth, state *ModelState, now time.Time) (expiredQuota bool, expiredNonQuota bool) {
	if state == nil || isUnauthorizedModelState(state) {
		return false, false
	}
	if state.NextRetryAfter.IsZero() && state.Quota.NextRecoverAt.IsZero() {
		return false, false
	}
	if hasActiveModelCooldown(auth, state, now) {
		return false, false
	}
	if state.Quota.Reason != "cloudflare challenge" && (state.Quota.Exceeded || state.Quota.Reason == "quota" || state.Quota.Reason == "credential_quota" || !state.Quota.NextRecoverAt.IsZero()) {
		expiredNonQuota = !state.nonQuotaCooldownUntil.IsZero() && !state.nonQuotaCooldownUntil.After(now)
		if !expiredNonQuota && state.credentialQuotaShadow != nil {
			_, expiredNonQuota = hasExpiredModelCooldown(nil, state.credentialQuotaShadow, now)
		}
		return true, expiredNonQuota
	}
	return false, true
}

func hasExpiredAuthCooldown(auth *Auth, now time.Time) (expiredQuota bool, expiredNonQuota bool) {
	if auth == nil || auth.Disabled || auth.Status == StatusDisabled || hasUnauthorizedAuthFailure(auth) {
		return false, false
	}
	if auth.Quota.Reason == "credential_quota" && !auth.Quota.NextRecoverAt.IsZero() && !auth.Quota.NextRecoverAt.After(now) {
		expiredQuota = true
	}
	hasNonCredQuotaDeadline := (!auth.NextRetryAfter.IsZero() && auth.Quota.Reason != "credential_quota") ||
		(!auth.Quota.NextRecoverAt.IsZero() && auth.Quota.Reason != "credential_quota") ||
		!auth.credentialRetryAfter.IsZero() ||
		!auth.nonQuotaCooldownUntil.IsZero()
	if hasNonCredQuotaDeadline && !isAuthActiveCooldown(auth, now) && !auth.credentialRetryAfter.After(now) && !auth.nonQuotaCooldownUntil.After(now) {
		expiredNonQuota = true
	}
	return expiredQuota, expiredNonQuota
}

func isStaleExecutionForAvailability(auth *Auth, modelState *ModelState, result Result, now time.Time, policy CredentialResultPolicy) bool {
	if auth == nil || result.ExecutionSeq == 0 {
		return false
	}
	seq := result.ExecutionSeq
	if result.Success {
		if auth.availabilityRecoveredSeq > 0 && seq <= auth.availabilityRecoveredSeq {
			return true
		}
		if modelState != nil && modelState.availabilityRecoveredSeq > 0 && seq <= modelState.availabilityRecoveredSeq {
			return true
		}
		if auth.quotaResetSeq > 0 && seq <= auth.quotaResetSeq {
			return true
		}
		if auth.fullQuotaResetSeq > 0 && seq <= auth.fullQuotaResetSeq {
			return true
		}
		if modelState != nil && modelState.quotaResetSeq > 0 && seq <= modelState.quotaResetSeq {
			return true
		}
		if modelState != nil && modelState.credentialQuotaWrapResetSeq > 0 && seq <= modelState.credentialQuotaWrapResetSeq {
			return true
		}
		if auth.cooldownExpiredSeq > 0 && seq <= auth.cooldownExpiredSeq && !hasActiveModelCooldown(auth, modelState, now) {
			return true
		}
		if modelState != nil && modelState.cooldownExpiredSeq > 0 && seq <= modelState.cooldownExpiredSeq {
			return true
		}
		if modelState != nil {
			expiredQuota, expiredNonQuota := hasExpiredModelCooldown(auth, modelState, now)
			if expiredQuota && modelState.cooldownRecordedSeq > 0 && seq <= modelState.cooldownRecordedSeq {
				return true
			}
			if expiredNonQuota {
				if nonQuotaSeq := modelStateNonQuotaRecordedSeq(modelState); nonQuotaSeq > 0 && seq <= nonQuotaSeq {
					return true
				}
			}
		}
		{
			expiredQuota, expiredNonQuota := hasExpiredAuthCooldown(auth, now)
			if expiredQuota && auth.cooldownRecordedSeq > 0 && seq <= auth.cooldownRecordedSeq {
				return true
			}
			if expiredNonQuota && !hasActiveModelCooldown(auth, modelState, now) {
				if nonQuotaSeq := authNonQuotaRecordedSeq(auth); nonQuotaSeq > 0 && seq <= nonQuotaSeq {
					return true
				}
			}
		}
		return false
	}

	// Token/grant rejections against the unchanged active credential must still condemn the active token and schedule refresh; rotation staleness is already guarded by RegistrationEpoch and CredentialVersion in isStaleExecutionResult.
	if isAuthTokenRejectionFailure(result) {
		return false
	}
	if auth.availabilityRecoveredSeq > 0 && seq <= auth.availabilityRecoveredSeq {
		return true
	}
	if modelState != nil && modelState.availabilityRecoveredSeq > 0 && seq <= modelState.availabilityRecoveredSeq {
		return true
	}
	isQuotaLike := isQuotaOrRateLimitFailure(result, policy)
	if isQuotaLike {
		if auth.quotaResetSeq > 0 && seq <= auth.quotaResetSeq {
			return true
		}
		if auth.fullQuotaResetSeq > 0 && seq <= auth.fullQuotaResetSeq {
			return true
		}
		if modelState != nil && modelState.quotaResetSeq > 0 && seq <= modelState.quotaResetSeq {
			return true
		}
		if modelState != nil && modelState.credentialQuotaWrapResetSeq > 0 && seq <= modelState.credentialQuotaWrapResetSeq {
			return true
		}
	}
	if auth.cooldownExpiredSeq > 0 && seq <= auth.cooldownExpiredSeq && !hasActiveModelCooldown(auth, modelState, now) {
		return true
	}
	if modelState != nil && modelState.cooldownExpiredSeq > 0 && seq <= modelState.cooldownExpiredSeq {
		return true
	}
	if modelState != nil {
		expiredQuota, expiredNonQuota := hasExpiredModelCooldown(auth, modelState, now)
		if expiredQuota && isQuotaLike {
			if quotaSeq := modelStateQuotaWatermarkSeq(modelState); quotaSeq > 0 && seq <= quotaSeq {
				return true
			}
		}
		if expiredNonQuota {
			if nonQuotaSeq := modelStateNonQuotaRecordedSeq(modelState); nonQuotaSeq > 0 && seq <= nonQuotaSeq {
				return true
			}
		}
	}
	{
		expiredQuota, expiredNonQuota := hasExpiredAuthCooldown(auth, now)
		if expiredQuota && isQuotaLike {
			if quotaSeq := authQuotaWatermarkSeq(auth); quotaSeq > 0 && seq <= quotaSeq {
				return true
			}
		}
		if expiredNonQuota && !hasActiveModelCooldown(auth, modelState, now) {
			if nonQuotaSeq := authNonQuotaRecordedSeq(auth); nonQuotaSeq > 0 && seq <= nonQuotaSeq {
				return true
			}
		}
	}
	return false
}

func rejectsAccessToken(result Result) bool {
	return !result.Success && (result.Error == nil || (result.Error.Code != ErrorCodeForceCooldown && result.Error.Code != ErrorCodeAlternateTokenUnauthorized && result.Error.Code != ErrorCodeTerminalUnauthorized && result.Error.Code != antigravityTerminalOAuthGrantCode)) && !shouldSkipCredentialCooldown(result.Error) && (statusCodeFromResult(result.Error) == http.StatusUnauthorized || isUnauthorizedError(result.Error))
}

func applyCredentialResult(ctx context.Context, auth *Auth, result Result, modelKey string, now time.Time, responseHeaders http.Header, policy CredentialResultPolicy, rejectsToken bool, currentSeq func() uint64) credentialResultEffect {
	var effect credentialResultEffect
	result.Model = modelKey
	result.CredentialScope = policy.CredentialScopedFailure(auth.Provider, result.Error, result.CredentialScope)
	if normalizeAccountGroupQuotaScope(auth, modelKey, result) {
		result.CredentialScope = true
	}
	if policy.FeedbackStale(auth, result, nil) {
		effect.stale = true
		return effect
	}
	modelState := existingModelState(auth, modelKey)
	if isStaleExecutionForAvailability(auth, modelState, result, now, policy) {
		effect.stale = true
		return effect
	}
	wasDisabled := auth.Disabled
	wasTerminalUnauthorized := hasUnauthorizedAuthFailure(auth)
	var modelExecution, observed, reset time.Time
	if modelState != nil {
		modelExecution, observed, reset = modelState.UpdatedAt, modelState.LastObservedAt, modelState.QuotaResetAt
	}
	hadAccountRetry := auth.credentialRetryAfter.After(now)

	// retainModelCooldown pins a still-live model cooldown against a success
	// from an execution dispatched before that cooldown was recorded. Such a
	// success predates the failure and proves nothing about recovery, so the
	// state transition it normally causes is skipped entirely.
	retainModelCooldown := modelKey != "" && !wasTerminalUnauthorized && result.ExecutionSeq > 0
	if retainModelCooldown {
		if existing := existingModelState(auth, modelKey); existing != nil && isModelStateActiveCooldown(existing, now) {
			effectiveSeq := existing.cooldownRecordedSeq
			if existing.quotaRecordedSeq > 0 &&
				!(existing.Quota.Exceeded && existing.Quota.NextRecoverAt.After(now)) &&
				!(existing.credentialQuotaShadow != nil && existing.credentialQuotaShadow.Quota.Exceeded && existing.credentialQuotaShadow.Quota.NextRecoverAt.After(now)) {
				effectiveSeq = existing.nonQuotaCooldownRecordedSeq
			}
			if effectiveSeq > 0 && result.ExecutionSeq <= effectiveSeq {
				modelState = existing
			} else {
				retainModelCooldown = false
			}
		} else {
			retainModelCooldown = false
		}
	}
	authSeq := auth.cooldownRecordedSeq
	if auth.quotaRecordedSeq > 0 && !hasActiveAuthQuotaCooldown(auth, now) {
		authSeq = auth.nonQuotaCooldownRecordedSeq
	}
	retainAuthCooldown := modelKey == "" && !wasTerminalUnauthorized && result.ExecutionSeq > 0 &&
		isAuthActiveCooldown(auth, now) && authSeq > 0 && result.ExecutionSeq <= authSeq
	retrySeq := authNonQuotaRecordedSeq(auth)
	retainCredentialRetry := !wasTerminalUnauthorized && result.ExecutionSeq > 0 &&
		!auth.credentialRetryAfter.IsZero() && auth.credentialRetryAfter.After(now) &&
		retrySeq > 0 && result.ExecutionSeq <= retrySeq
	retainCredentialQuota := !wasTerminalUnauthorized && result.ExecutionSeq > 0 &&
		((auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)) || (AccountGroupKey(auth) != "" && hasActiveAuthQuotaCooldown(auth, now))) &&
		auth.cooldownRecordedSeq > 0 && result.ExecutionSeq <= auth.cooldownRecordedSeq
	effect.retainedCooldown = retainModelCooldown || retainAuthCooldown || retainCredentialRetry || retainCredentialQuota

	isDisabled := auth.Disabled || auth.Status == StatusDisabled
	if result.Success {
		recoverySeq := result.ExecutionSeq
		if recoverySeq == 0 && currentSeq != nil {
			recoverySeq = currentSeq()
		}
		if result.OperatorVerify && result.CompletedResponse && !result.SkipQuotaObservation &&
			!isDisabled && !wasTerminalUnauthorized &&
			!retainModelCooldown && !retainAuthCooldown && !retainCredentialRetry && !retainCredentialQuota &&
			((auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)) || (AccountGroupKey(auth) != "" && hasActiveAuthQuotaCooldown(auth, now))) {
			// A completed, operator-triggered account-pinned verify dispatched after the
			// credential_quota cooldown was recorded proves the quota is available again.
			releaseCredentialQuota(auth, auth.Clone(), now, false)
			effect.releasedCredentialQuota = true
			if recoverySeq > auth.quotaResetSeq {
				auth.quotaResetSeq = recoverySeq
			}
			if resetFence := verificationResetFenceAt(result.ObservedAt, result.StartedAt); !resetFence.IsZero() {
				auth.QuotaResetAt = laterTime(auth.QuotaResetAt, resetFence)
			}
		}
		if result.CompletedResponse && !result.SkipQuotaObservation && !isDisabled && !wasTerminalUnauthorized && !((auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)) || (AccountGroupKey(auth) != "" && hasActiveAuthQuotaCooldown(auth, now))) && !retainModelCooldown && !retainAuthCooldown && !retainCredentialRetry && !retainCredentialQuota {
			auth.InferenceVerified = true
			auth.LastInferenceVerifiedAt = now
			effect.appliedVerification = true
		}
		if !isDisabled {
			clearTOSViolationMetadata(auth)
			clearClaudeAccountOnHoldMetadata(auth)
		}
		if isDisabled {
			// A disabled credential (operator action or terminal TOS) stays
			// unavailable until explicitly re-enabled; a late in-flight success
			// must not reset model states or flip availability back to active.
			auth.Unavailable = true
		} else if wasTerminalUnauthorized {
			if modelKey != "" {
				modelWasActive := modelStateHasActiveImpairment(auth, existingModelState(auth, modelKey), now)
				if AccountGroupKey(auth) != "" {
					promoteLegacyAuthQuotaBeforeModelState(auth, now)
				}
				state := ensureModelState(auth, modelKey)
				modelState = state
				if !modelWasActive {
					promoteExpiredModelCooldownWatermarks(state, now)
				}
				resetModelState(state, now)
				if modelWasActive && recoverySeq > state.availabilityRecoveredSeq {
					state.availabilityRecoveredSeq = recoverySeq
				}
			}
		} else if effect.releasedCredentialQuota {
			// releaseCredentialQuota already cleared the credential_quota layer and
			// reinstated any independent per-model shadow or auth-level cooldowns;
			// skip the generic success reset so those independent timers survive.
			if modelKey != "" {
				modelState = existingModelState(auth, modelKey)
				if modelState != nil && !isModelStateActiveCooldown(modelState, now) && recoverySeq > modelState.availabilityRecoveredSeq {
					modelState.availabilityRecoveredSeq = recoverySeq
				}
			}
		} else if (auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)) || (modelKey != "" && AccountGroupKey(auth) != "" && hasActiveAuthQuotaCooldown(auth, now)) {
			// Retain active credential-scoped cooldown
		} else if retainModelCooldown || retainAuthCooldown || retainCredentialRetry {
			// Retain a cooldown recorded after this execution was dispatched.
		} else if modelKey != "" {
			existingState := existingModelState(auth, modelKey)
			modelWasActive := modelStateHasActiveImpairment(auth, existingState, now)
			releasedModelQuota := !result.SkipQuotaObservation && modelStateHasActiveModelQuota(existingState, now)
			hadActiveAuthRetry := auth.credentialRetryAfter.After(now) || auth.nonAuthCredentialRetryAfter.After(now)
			hadExpiredAuthRetry := !hadActiveAuthRetry && (!auth.credentialRetryAfter.IsZero() || !auth.nonAuthCredentialRetryAfter.IsZero())
			state := ensureModelState(auth, modelKey)
			modelState = state
			if !modelWasActive {
				promoteExpiredModelCooldownWatermarks(state, now)
			}
			if state.credentialQuotaShadow != nil {
				preserveModelStateRecoveryWatermarks(state, state.credentialQuotaShadow)
				observed = laterTime(observed, state.credentialQuotaShadow.LastObservedAt)
			}
			resetModelState(state, now)
			if releasedModelQuota {
				effect.releasedModelQuota = true
				if recoverySeq > state.quotaResetSeq {
					state.quotaResetSeq = recoverySeq
				}
				if resetFence := verificationResetFenceAt(result.ObservedAt, result.StartedAt); !resetFence.IsZero() {
					state.QuotaResetFenceAt = laterTime(state.QuotaResetFenceAt, resetFence)
				}
			}
			if modelWasActive && recoverySeq > state.availabilityRecoveredSeq {
				state.availabilityRecoveredSeq = recoverySeq
			}
			if hadExpiredAuthRetry && auth.cooldownRecordedSeq > auth.cooldownExpiredSeq {
				auth.cooldownExpiredSeq = auth.cooldownRecordedSeq
			}
			auth.credentialRetryAfter = time.Time{}
			auth.authCredentialRebindUntil = time.Time{}
			auth.nonAuthCredentialRetryAfter = time.Time{}
			auth.nonAuthCredentialLastError = nil
			auth.nonAuthCredentialRebindUntil = time.Time{}
			if auth.forceCooldownUntil.After(now) && !auth.quotaForceCooldownUntil.Equal(auth.forceCooldownUntil) {
				auth.nonQuotaCooldownUntil = auth.forceCooldownUntil
			} else {
				auth.nonQuotaCooldownUntil = time.Time{}
			}
			if hadActiveAuthRetry && recoverySeq > auth.availabilityRecoveredSeq {
				auth.availabilityRecoveredSeq = recoverySeq
			}
			updateAggregatedAvailability(auth, now)
			if !auth.Disabled && auth.Status != StatusDisabled && (!hasModelError(auth, now) || recoveredModelSummary(auth, now)) && !effectiveAuthForceUntil(auth).After(now) {
				auth.LastError = nil
				auth.StatusMessage = ""
				auth.Status = StatusActive
			}
		} else {
			releasedAuthQuota := !result.SkipQuotaObservation && AccountGroupKey(auth) != "" && hasActiveAuthQuotaCooldown(auth, now)
			authWasActive := authStateHasActiveImpairment(auth, now)
			if !authWasActive {
				promoteExpiredAuthCooldownWatermarks(auth, now)
				for _, st := range auth.ModelStates {
					promoteExpiredModelCooldownWatermarks(st, now)
				}
			}
			clearAuthStateOnSuccess(auth, now)
			if releasedAuthQuota {
				effect.releasedCredentialQuota = true
				if recoverySeq > auth.quotaResetSeq {
					auth.quotaResetSeq = recoverySeq
				}
				if resetFence := verificationResetFenceAt(result.ObservedAt, result.StartedAt); !resetFence.IsZero() {
					auth.QuotaResetAt = laterTime(auth.QuotaResetAt, resetFence)
				}
			}
			if authWasActive && recoverySeq > auth.availabilityRecoveredSeq {
				auth.availabilityRecoveredSeq = recoverySeq
			}
		}
	} else {
		if modelKey != "" {
			if auth.Disabled || auth.Status == StatusDisabled {
				// A disabled credential (operator action or terminal TOS) is
				// terminal until explicitly re-enabled; a late failure must not
				// overwrite its disabled state or arm a new cooldown.
			} else if !shouldSkipCredentialCooldown(result.Error) {
				disableCooling := policy.DisableCooling
				if result.Error != nil && result.Error.Code == ErrorCodeForceCooldown {
					disableCooling = false
				}
				if AccountGroupKey(auth) != "" {
					promoteLegacyAuthQuotaBeforeModelState(auth, now)
				}
				state := ensureModelState(auth, modelKey)
				modelState = state
				// Normalize a naturally expired credential-quota wrap before
				// applying a new result (issue #6690): reinstate the
				// independent layer (or a clean slate) and drop stale wrap
				// provenance so a future window snapshots fresh state.
				if (state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota") &&
					!(auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)) {
					releaseModelWrap(state, now)
				}
				promoteExpiredModelCooldownWatermarks(state, now)
				promoteExpiredAuthCooldownWatermarks(auth, now)
				// Two-layer handling (issue #6690): while an auth-level
				// credential quota wraps the credential, a non-credential
				// own failure is applied to the independent layer (shadow)
				// so its deadline/backoff never inherit the propagated
				// quota; the outer fields are then composed from both
				// layers. Credential-scoped failures refresh the outer
				// layer and are never independent.
				outerState := state
				savedOuterState := state.cloneShallow()
				ownLayerPending := !result.CredentialScope &&
					auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)
				if ownLayerPending {
					prevState := state.cloneShallow()
					if state.credentialQuotaShadow != nil {
						preservedSeq := state.credentialQuotaShadow.cooldownRecordedSeq
						*state = *state.credentialQuotaShadow.cloneShallow()
						state.cooldownRecordedSeq = preservedSeq
					} else {
						fresh := &ModelState{}
						*state = *fresh
					}
					preserveModelStateRecoveryWatermarks(state, prevState)
					promoteExpiredModelCooldownWatermarks(state, now)
				}
				seedInitialForceCooldownDeadlines(auth)
				seedModelForceCooldownDeadline(state)
				state.Unavailable = true
				state.Status = StatusError
				state.UpdatedAt = now
				prevModelRetryAfter := state.NextRetryAfter
				prevModelForceUntil := state.forceCooldownUntil
				prevModelQuota := cooldownFieldsOf(state.Quota)
				// A credential_quota wrapper is not a model quota window; a wrapped model's own window lives on its shadow.
				hadModelQuotaWindow := modelStateHasActiveModelQuota(state, now)
				hadCredQuotaWindow := auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)
				prevModelQuotaSignals := maps.Clone(state.Quota.cooldownSignals)
				prevModelLastErr := cloneError(state.LastError)
				prevModelStatusMsg := state.StatusMessage
				prevAuthLastErr := cloneError(auth.LastError)
				prevAuthStatusMsg := auth.StatusMessage
				isAntigravityProvider := executorKeyFromAuth(auth) == "antigravity"
				incomingAntigravityTransient404 := isAntigravityProvider && isAntigravityTransientNotFoundResultError(result.Error)
				var ownModelForceDeadline time.Time
				var ownModelNonQuotaDeadline time.Time
				isForceResult := isForceCooldownError(result.Error)
				appliedCredQuotaWrap := false
				if !result.CredentialScope && isQuotaCooldownResultError(result.Error) &&
					state.Quota.Reason == "cloudflare challenge" && state.Quota.NextRecoverAt.After(now) {
					preserveModelNonQuotaBeforeQuotaOverlay(state, now)
				}
				if result.Error != nil {
					state.LastError = cloneError(result.Error)
					recordAntigravityCreditsRetryHint(state.LastError, result)
					state.StatusMessage = result.Error.Message
					if !wasTerminalUnauthorized {
						auth.LastError = cloneError(result.Error)
						auth.StatusMessage = result.Error.Message
					}
				}

				statusCode := statusCodeFromResult(result.Error)
				if isModelSupportResultError(result.Error) {
					if disableCooling {
						state.NextRetryAfter = time.Time{}
					} else if result.RetryAfter != nil && *result.RetryAfter > 0 {
						state.NextRetryAfter = now.Add(*result.RetryAfter)
					} else {
						next := now.Add(12 * time.Hour)
						state.NextRetryAfter = next
					}
					ownModelNonQuotaDeadline = state.NextRetryAfter
				} else if isCloudflareChallengeResultError(result.Error) {
					cfBackoff := 0
					if prevModelQuota.Reason == "cloudflare challenge" {
						cfBackoff = prevModelQuota.BackoffLevel
					} else if state.NonQuota != nil && state.NonQuota.Challenge.Reason == "cloudflare challenge" {
						cfBackoff = state.NonQuota.Challenge.BackoffLevel
					}
					next, backoffLevel := nextCloudflareCooldown(cfBackoff, disableCooling, now)
					state.NextRetryAfter = next
					ownModelNonQuotaDeadline = next
					state.StatusMessage = "cloudflare challenge"
					if auth.LastError != nil && !wasTerminalUnauthorized {
						auth.StatusMessage = "cloudflare challenge"
					}
					applyCooldownFields(&state.Quota, QuotaState{
						Exceeded:      true,
						Reason:        "cloudflare challenge",
						NextRecoverAt: next,
						BackoffLevel:  backoffLevel,
					})
				} else if isInvalidGrantResultError(result.Error) || isCreditBalanceTooLowResultError(result.Error) {
					if disableCooling {
						state.NextRetryAfter = time.Time{}
					} else {
						state.NextRetryAfter = now.Add(30 * time.Minute)
					}
					ownModelNonQuotaDeadline = state.NextRetryAfter
				} else if !result.CredentialScope && isTransientRateLimitResultError(result.Error) && statusCode == http.StatusTooManyRequests {
					// Transient per-turn capacity rejection (issue 7017): cool
					// only the reporting model until the provider retry hint.
					// The credential quota is not exhausted, so no quota state
					// is written and the quota exponential backoff never moves;
					// a still-live genuine quota deadline is left untouched and
					// keeps blocking through the generic retry branches below.
					next := transientRateLimitRetryAfterWithPolicy(now, result.RetryAfter, disableCooling, policy.TransientErrorCooldownSeconds)
					ownModelNonQuotaDeadline = next
					if isForceResult {
						ownModelForceDeadline = next
					}
					if !next.IsZero() && state.Quota.Exceeded && state.Quota.NextRecoverAt.After(next) {
						next = state.Quota.NextRecoverAt
					}
					if next.IsZero() && state.Quota.Exceeded && state.Quota.NextRecoverAt.After(now) {
						next = state.Quota.NextRecoverAt
					}
					state.NextRetryAfter = next
					state.Unavailable = !next.IsZero()
				} else if isTOSViolationResultError(result.Error) {
					// Terminal TOS suspension: keep the model state blocked
					// without a retry deadline; the auth-level terminal state
					// is finalized below.
					state.NextRetryAfter = time.Time{}
					state.Unavailable = true
					state.Status = StatusDisabled
					state.StatusMessage = "tos_violation"
				} else {
					switch statusCode {
					case 401, 402, 403:
						if disableCooling {
							state.NextRetryAfter = time.Time{}
						} else {
							next := now.Add(30 * time.Minute)
							state.NextRetryAfter = next
						}
					case 404:
						if disableCooling {
							state.NextRetryAfter = time.Time{}
						} else if result.RetryAfter != nil && *result.RetryAfter > 0 {
							state.NextRetryAfter = now.Add(*result.RetryAfter)
						} else {
							next := now.Add(12 * time.Hour)
							state.NextRetryAfter = next
						}
					case 429:
						prevWasChallenge := state.Quota.Reason == "cloudflare challenge"
						prevStateQuotaActive := state.Quota.Exceeded && !prevWasChallenge && state.Quota.NextRecoverAt.After(now)
						var prevStateRecoverAt time.Time
						var prevStateCooldownSignals map[string]string
						if prevStateQuotaActive {
							prevStateRecoverAt = state.Quota.NextRecoverAt
							prevStateCooldownSignals = maps.Clone(state.Quota.cooldownSignals)
						}
						var next time.Time
						var credentialNext time.Time
						keptPriorStateQuota := false
						backoffLevel := 0
						if !prevWasChallenge {
							backoffLevel = state.Quota.BackoffLevel
						}
						if result.CredentialScope {
							backoffLevel = 0
							if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" {
								backoffLevel = auth.Quota.BackoffLevel
							}
						}
						if !disableCooling {
							reusedOpenWindow := false
							var baseBackoffBefore int
							if result.RetryAfter != nil {
								next, _ = QuotaRecoveryWindow(QuotaState{BackoffLevel: backoffLevel}, now, result.RetryAfter)
							} else {
								quotaForFailure := state.Quota
								if prevWasChallenge {
									quotaForFailure = QuotaState{}
								}
								if result.CredentialScope {
									if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" {
										quotaForFailure = auth.Quota
									} else {
										quotaForFailure.NextRecoverAt = time.Time{}
										quotaForFailure.BackoffLevel = 0
									}
								}
								reusedOpenWindow = quotaForFailure.NextRecoverAt.After(now)
								baseBackoffBefore = quotaForFailure.BackoffLevel
								next, backoffLevel = quotaCooldownAfterFailure(quotaForFailure, now)
							}
							credentialNext = next
							if isForceResult {
								if result.RetryAfter != nil || !reusedOpenWindow {
									ownModelForceDeadline = credentialNext
								} else if result.CredentialScope {
									if auth.credQuotaForceUntil.After(now) {
										ownModelForceDeadline = auth.credQuotaForceUntil
									} else {
										ownModelForceDeadline, _ = quotaCooldownAfterFailure(QuotaState{BackoffLevel: baseBackoffBefore}, now)
									}
								} else if prevModelForceUntil.After(now) {
									ownModelForceDeadline = prevModelForceUntil
								} else {
									ownModelForceDeadline, _ = quotaCooldownAfterFailure(QuotaState{BackoffLevel: baseBackoffBefore}, now)
								}
							}
							if prevStateQuotaActive && (prevStateRecoverAt.After(next) || (!result.CredentialScope && result.RetryAfter == nil)) {
								next = prevStateRecoverAt
								keptPriorStateQuota = true
							} else if result.CredentialScope && result.RetryAfter == nil && auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
								// quotaCooldownAfterFailure reused the open credential_quota window.
								keptPriorStateQuota = prevStateQuotaActive && prevStateRecoverAt.Equal(next)
							}
						}
						var cooldownSignals map[string]string
						if !disableCooling {
							if keptPriorStateQuota {
								cooldownSignals = prevStateCooldownSignals
							} else {
								cooldownSignals = rejectedClaudeSignalsForCooldown(result.Provider, responseHeaders)
								if len(cooldownSignals) == 0 && prevStateQuotaActive && prevStateRecoverAt.Equal(next) {
									cooldownSignals = prevStateCooldownSignals
								}
							}
						}
						state.NextRetryAfter = next
						if state.nonQuotaCooldownUntil.After(state.NextRetryAfter) {
							state.NextRetryAfter = state.nonQuotaCooldownUntil
						}
						if state.NonQuota != nil && state.NonQuota.Challenge.NextRecoverAt.After(state.NextRetryAfter) {
							state.NextRetryAfter = state.NonQuota.Challenge.NextRecoverAt
						}
						applyCooldownFields(&state.Quota, QuotaState{
							Exceeded:        true,
							Reason:          "quota",
							NextRecoverAt:   next,
							BackoffLevel:    backoffLevel,
							cooldownSignals: cooldownSignals,
						})
						// Non-credential own failures re-derive their independent layer
						// below, so a stale shadow is dropped. A credential-scoped
						// report must not erase an existing independent layer: it only
						// refreshes the propagated outer layer.
						if !result.CredentialScope {
							if !disableCooling && strings.EqualFold(strings.TrimSpace(auth.Provider), "devin") &&
								result.Error != nil && isDevinQuotaExhaustionMessage(result.Error.Message) {
								if state.credentialQuotaShadow != nil && isModelStateActiveCooldown(state.credentialQuotaShadow, now) {
									// Keep the existing active independent layer beneath repeated quota reports.
								} else if prevModelRetryAfter.After(now) && !isDevinQuotaExhaustionMessage(devinStateErrorText(savedOuterState)) {
									preserved := savedOuterState.cloneShallow()
									preserved.NextRetryAfter = prevModelRetryAfter
									preserved.Unavailable = true
									preserved.Status = StatusError
									preserved.credentialQuotaPropagated = false
									preserved.credentialQuotaShadow = nil
									state.credentialQuotaShadow = preserved
								} else {
									state.credentialQuotaShadow = nil
								}
							} else {
								state.credentialQuotaShadow = nil
							}
						} else if !disableCooling && !state.credentialQuotaPropagated && savedOuterState.Quota.Reason != "credential_quota" {
							// First wrap of the reporting model: preserve any live prior
							// own block (including an ordinary model-scoped 429, which
							// quota restoration does not supersede). An outer
							// credential_quota label instead proves a prior wrap whose
							// state must never be snapshotted as independence.
							priorIndependent := prevModelRetryAfter.After(now) && !isDevinQuotaExhaustionMessage(devinStateErrorText(savedOuterState))
							if priorIndependent {
								preserved := savedOuterState.cloneShallow()
								preserved.NextRetryAfter = prevModelRetryAfter
								preserved.Unavailable = true
								preserved.Status = StatusError
								state.credentialQuotaShadow = preserved
							} else {
								state.credentialQuotaShadow = nil
							}
						}
						if result.CredentialScope && !disableCooling {
							appliedCredQuotaWrap = true
							prevAuthCredActive := auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)
							prevAuthCredRecoverAt := auth.Quota.NextRecoverAt
							prevAuthCredSignals := maps.Clone(auth.Quota.cooldownSignals)
							var credCooldownSignals map[string]string
							if prevAuthCredActive && (prevAuthCredRecoverAt.After(credentialNext) || result.RetryAfter == nil) {
								credCooldownSignals = prevAuthCredSignals
							} else {
								credCooldownSignals = rejectedClaudeSignalsForCooldown(result.Provider, responseHeaders)
								if len(credCooldownSignals) == 0 && prevAuthCredActive && prevAuthCredRecoverAt.Equal(credentialNext) {
									credCooldownSignals = prevAuthCredSignals
								}
							}
							propagateCredentialQuotaToModelStatesLocked(auth, state, credentialNext, backoffLevel, credCooldownSignals, prevAuthCredActive, prevAuthCredRecoverAt, now)
							if !wasTerminalUnauthorized {
								auth.Unavailable = true
								authNext := credentialNext
								if prevAuthCredActive && prevAuthCredRecoverAt.After(authNext) {
									authNext = prevAuthCredRecoverAt
								}
								auth.Quota.Exceeded = true
								auth.Quota.Reason = "credential_quota"
								auth.Quota.NextRecoverAt = authNext
								auth.Quota.BackoffLevel = backoffLevel
								auth.Quota.cooldownSignals = maps.Clone(credCooldownSignals)
								auth.Quota.cooldownEvaluated = true
								auth.NextRetryAfter = authNext
								if authNext.After(state.Quota.NextRecoverAt) || (prevAuthCredActive && result.RetryAfter == nil) {
									state.Quota.NextRecoverAt = authNext
									state.Quota.cooldownSignals = maps.Clone(credCooldownSignals)
									if state.NextRetryAfter.Before(authNext) {
										state.NextRetryAfter = authNext
									}
								}
								if isForceResult && ownModelForceDeadline.After(auth.credQuotaForceUntil) {
									auth.credQuotaForceUntil = ownModelForceDeadline
								}
								auth.forceCooldownSeeded = true
								// The reporting model is now part of the wrap too: mark it
								// so a later credential report from another model cannot
								// snapshot this credential-derived state as independent.
								state.credentialQuotaPropagated = true
							}
						}
					default:
						var retryAfter *time.Duration
						if isTransientCooldownStatus(statusCode) {
							retryAfter = result.RetryAfter
						}
						state.NextRetryAfter = transientRetryDeadline(now, retryAfter, disableCooling, policy.TransientErrorCooldownSeconds)
						state.Unavailable = !state.NextRetryAfter.IsZero()
					}
					if !isQuotaCooldownResultError(result.Error) {
						ownModelNonQuotaDeadline = state.NextRetryAfter
					}
				}

				if disableCooling && !isTOSViolationResultError(result.Error) && state.NextRetryAfter.IsZero() && state.Quota.NextRecoverAt.IsZero() {
					state.Unavailable = false
					state.Quota.Exceeded = false
				}
				if isForceResult && state.NextRetryAfter.IsZero() {
					state.NextRetryAfter = now.Add(transientErrorCooldown)
					state.Unavailable = true
				}
				if isForceResult && !isQuotaCooldownResultError(result.Error) && state.NextRetryAfter.After(ownModelNonQuotaDeadline) {
					ownModelNonQuotaDeadline = state.NextRetryAfter
				}
				isCapacity503Only := !isForceResult && isNonForcedAntigravityCapacity503ResultError(result.Error)
				isNonAuthNonQuota := !isRefreshClearableCredentialError(result.Error)
				if !result.CredentialScope && ownModelNonQuotaDeadline.After(now) {
					state.recordNonQuotaFailure(now, isForceResult, ownModelNonQuotaDeadline)
				}
				if incomingAntigravityTransient404 && ownModelNonQuotaDeadline.After(now) && ownModelNonQuotaDeadline.After(state.transientNotFoundUntil) {
					state.transientNotFoundUntil = ownModelNonQuotaDeadline
				} else if isAntigravityProvider && !incomingAntigravityTransient404 && !isQuotaCooldownResultError(result.Error) && ownModelNonQuotaDeadline.After(now) && ownModelNonQuotaDeadline.After(state.nonTransientNotFoundUntil) {
					state.nonTransientNotFoundUntil = ownModelNonQuotaDeadline
					state.nonTransientNotFoundError = cloneError(result.Error)
				}
				if !result.CredentialScope && isCloudflareChallengeResultError(result.Error) &&
					prevModelQuota.Exceeded && prevModelQuota.Reason == "quota" && prevModelQuota.NextRecoverAt.After(now) &&
					(!disableCooling || state.quotaForceCooldownUntil.After(now)) {
					restoredQuota := prevModelQuota
					if disableCooling && restoredQuota.NextRecoverAt.After(state.quotaForceCooldownUntil) {
						restoredQuota.NextRecoverAt = state.quotaForceCooldownUntil
					}
					restoredQuota.cooldownSignals = prevModelQuotaSignals
					applyCooldownFields(&state.Quota, restoredQuota)
					if restoredQuota.NextRecoverAt.After(state.NextRetryAfter) {
						state.NextRetryAfter = restoredQuota.NextRecoverAt
					}
				}
				if ownModelNonQuotaDeadline.After(state.nonQuotaCooldownUntil) {
					state.nonQuotaCooldownUntil = ownModelNonQuotaDeadline
				}
				if !isCapacity503Only && ownModelNonQuotaDeadline.After(state.nonCapacityCooldownUntil) {
					state.nonCapacityCooldownUntil = ownModelNonQuotaDeadline
				}
				if isNonAuthNonQuota {
					if ownModelNonQuotaDeadline.After(state.nonAuthNonQuotaCooldownUntil) {
						state.nonAuthNonQuotaCooldownUntil = ownModelNonQuotaDeadline
					}
					if !isCapacity503Only && ownModelNonQuotaDeadline.After(state.nonAuthNonCapacityCooldownUntil) {
						state.nonAuthNonCapacityCooldownUntil = ownModelNonQuotaDeadline
					}
				}
				if !appliedCredQuotaWrap {
					if result.CredentialScope && auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.credQuotaForceUntil.After(now) && auth.Quota.NextRecoverAt.After(now) {
						lastErr := cloneError(state.LastError)
						statusMsg := state.StatusMessage
						prevState := state.cloneShallow()
						*state = *savedOuterState
						preserveModelStateRecoveryWatermarks(state, prevState)
						state.LastError = lastErr
						state.StatusMessage = statusMsg
						state.Unavailable = true
						state.Status = StatusError
						if state.NextRetryAfter.Before(auth.credQuotaForceUntil) {
							state.NextRetryAfter = auth.credQuotaForceUntil
						}
						if ownModelNonQuotaDeadline.After(state.nonQuotaCooldownUntil) {
							state.nonQuotaCooldownUntil = ownModelNonQuotaDeadline
						}
						if !isCapacity503Only && ownModelNonQuotaDeadline.After(state.nonCapacityCooldownUntil) {
							state.nonCapacityCooldownUntil = ownModelNonQuotaDeadline
						}
						if isNonAuthNonQuota {
							if ownModelNonQuotaDeadline.After(state.nonAuthNonQuotaCooldownUntil) {
								state.nonAuthNonQuotaCooldownUntil = ownModelNonQuotaDeadline
							}
							if !isCapacity503Only && ownModelNonQuotaDeadline.After(state.nonAuthNonCapacityCooldownUntil) {
								state.nonAuthNonCapacityCooldownUntil = ownModelNonQuotaDeadline
							}
						}
						state.UpdatedAt = now
					} else {
						if isForceResult {
							if ownModelForceDeadline.IsZero() {
								ownModelForceDeadline = state.NextRetryAfter
							}
							if ownModelForceDeadline.After(prevModelForceUntil) {
								state.forceCooldownUntil = ownModelForceDeadline
							} else {
								state.forceCooldownUntil = prevModelForceUntil
							}
						} else {
							state.forceCooldownUntil = prevModelForceUntil
						}
						state.forceCooldownSeeded = true
						if isForceResult && isQuotaCooldownResultError(result.Error) && ownModelForceDeadline.After(state.quotaForceCooldownUntil) {
							state.quotaForceCooldownUntil = ownModelForceDeadline
						}
						if state.forceCooldownUntil.After(now) {
							if state.NextRetryAfter.Before(state.forceCooldownUntil) {
								state.NextRetryAfter = state.forceCooldownUntil
							}
							state.Unavailable = true
							state.Status = StatusError
							if (!state.Quota.Exceeded || state.Quota.NextRecoverAt.IsZero()) && prevModelQuota.Exceeded && prevModelQuota.NextRecoverAt.After(now) {
								restored := prevModelQuota
								if disableCooling && restored.NextRecoverAt.After(state.forceCooldownUntil) {
									restored.NextRecoverAt = state.forceCooldownUntil
								}
								restored.cooldownSignals = prevModelQuotaSignals
								applyCooldownFields(&state.Quota, restored)
							}
						}
					}
				}
				// A later failure only extends a still-live cooldown; it never
				// shortens one. A deliberate zero write (disableCooling) still
				// clears the deadline.
				if !state.NextRetryAfter.IsZero() && prevModelRetryAfter.After(state.NextRetryAfter) && prevModelRetryAfter.After(now) {
					state.NextRetryAfter = prevModelRetryAfter
					if incomingAntigravityTransient404 && prevModelLastErr != nil && !isAntigravityTransientNotFoundResultError(prevModelLastErr) {
						state.LastError = cloneError(prevModelLastErr)
						if prevModelStatusMsg != "" {
							state.StatusMessage = prevModelStatusMsg
						} else {
							state.StatusMessage = prevModelLastErr.Message
						}
						if !wasTerminalUnauthorized && prevAuthLastErr != nil && !isAntigravityTransientNotFoundResultError(prevAuthLastErr) {
							auth.LastError = cloneError(prevAuthLastErr)
							auth.StatusMessage = prevAuthStatusMsg
						}
					}
				}
				// Capture the dispatch watermark before composing layers so the
				// independent shadow carries this failure's stale-success
				// protection (issue #6690).
				cooldownSeq := currentSeq()
				if cooldownSeq > state.cooldownRecordedSeq {
					state.cooldownRecordedSeq = cooldownSeq
				}
				newModelQuotaWindow := false
				if !result.CredentialScope && !disableCooling && isQuotaCooldownResultError(result.Error) {
					// A new quota window keeps only its own provenance, even an unknown one.
					if !hadModelQuotaWindow {
						newModelQuotaWindow = true
						state.quotaRecordedSeq = 0
						state.QuotaObservedAt = time.Time{}
					}
					if cooldownSeq > state.quotaRecordedSeq {
						state.quotaRecordedSeq = cooldownSeq
					}
					if !result.ObservedAt.IsZero() {
						state.QuotaObservedAt = laterTime(state.QuotaObservedAt, result.ObservedAt)
					}
				} else if ownModelNonQuotaDeadline.After(now) {
					if cooldownSeq > state.nonQuotaCooldownRecordedSeq {
						state.nonQuotaCooldownRecordedSeq = cooldownSeq
					}
				}
				if ownLayerPending {
					// Compose the outer presentation from the saved propagated layer and the independent layer just updated in place.
					independent := state.cloneShallow()
					outer := savedOuterState.cloneShallow()
					if isModelStateActiveCooldown(independent, now) {
						outer.credentialQuotaShadow = independent
					} else {
						outer.credentialQuotaShadow = nil
					}
					if cooldownSeq > outer.cooldownRecordedSeq {
						outer.cooldownRecordedSeq = cooldownSeq
					}
					if wrapSeq := authQuotaWatermarkSeq(auth); wrapSeq > outer.credentialQuotaWrapSeq {
						outer.credentialQuotaWrapSeq = wrapSeq
					}
					preserveModelStateRecoveryWatermarks(outer, state)
					// Readers combine the wrapper's quota watermarks with the shadow's, so a new window clears the wrapper's too.
					if newModelQuotaWindow {
						outer.quotaRecordedSeq = 0
						outer.QuotaObservedAt = time.Time{}
					}
					// A composed outer state is wrapped by definition; stamp it so
					// a later credential report cannot mistake it for unwrapped.
					outer.credentialQuotaPropagated = true
					outer.Unavailable = true
					outer.Status = StatusError
					outer.UpdatedAt = now
					outer.LastError = cloneError(state.LastError)
					outer.StatusMessage = state.StatusMessage
					if state.NextRetryAfter.After(outer.NextRetryAfter) {
						outer.NextRetryAfter = state.NextRetryAfter
					}
					if auth.Quota.NextRecoverAt.After(outer.NextRetryAfter) {
						outer.NextRetryAfter = auth.Quota.NextRecoverAt
					}
					if !(outer.Quota.Exceeded && outer.Quota.Reason == "credential_quota") {
						applyCooldownFields(&outer.Quota, QuotaState{
							Exceeded:        true,
							Reason:          "credential_quota",
							NextRecoverAt:   auth.Quota.NextRecoverAt,
							BackoffLevel:    auth.Quota.BackoffLevel,
							cooldownSignals: auth.Quota.cooldownSignals,
						})
					}
					*outerState = *outer
					state = outerState
					modelState = state
				}
				if result.CredentialScope && !disableCooling && statusCodeFromResult(result.Error) == 429 {
					if cooldownSeq > auth.cooldownRecordedSeq {
						auth.cooldownRecordedSeq = cooldownSeq
					}
					isQuota := isQuotaCooldownResultError(result.Error)
					if isQuota {
						if !hadCredQuotaWindow {
							auth.quotaRecordedSeq = 0
							auth.QuotaObservedAt = time.Time{}
						}
						if cooldownSeq > auth.quotaRecordedSeq {
							auth.quotaRecordedSeq = cooldownSeq
						}
						if !result.ObservedAt.IsZero() {
							auth.QuotaObservedAt = laterTime(auth.QuotaObservedAt, result.ObservedAt)
						}
						if (appliedCredQuotaWrap || state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota") &&
							cooldownSeq > state.credentialQuotaWrapSeq {
							state.credentialQuotaWrapSeq = cooldownSeq
						}
					}
					for _, otherState := range auth.ModelStates {
						if otherState != nil && otherState != state {
							if cooldownSeq > otherState.cooldownRecordedSeq {
								otherState.cooldownRecordedSeq = cooldownSeq
							}
							if isQuota && cooldownSeq > otherState.credentialQuotaWrapSeq {
								otherState.credentialQuotaWrapSeq = cooldownSeq
							}
						}
					}
				}
				if result.CredentialScope && !disableCooling && !appliedCredQuotaWrap && !isTOSViolationResultError(result.Error) && !wasTerminalUnauthorized && ownModelNonQuotaDeadline.After(now) {
					if ownModelNonQuotaDeadline.After(auth.credentialRetryAfter) {
						auth.credentialRetryAfter = ownModelNonQuotaDeadline
					}
					if isRefreshClearableCredentialError(result.Error) {
						if ownModelNonQuotaDeadline.After(auth.authCredentialRebindUntil) {
							auth.authCredentialRebindUntil = ownModelNonQuotaDeadline
						}
					} else {
						if ownModelNonQuotaDeadline.After(auth.nonAuthCredentialRetryAfter) {
							auth.nonAuthCredentialRetryAfter = ownModelNonQuotaDeadline
							auth.nonAuthCredentialLastError = cloneError(result.Error)
						} else if auth.nonAuthCredentialLastError == nil {
							auth.nonAuthCredentialLastError = cloneError(result.Error)
						}
						if shouldRebindSessionAffinityOnError(result.Error) && ownModelNonQuotaDeadline.After(auth.nonAuthCredentialRebindUntil) {
							auth.nonAuthCredentialRebindUntil = ownModelNonQuotaDeadline
						}
					}
					if ownModelNonQuotaDeadline.After(auth.nonQuotaCooldownUntil) {
						auth.nonQuotaCooldownUntil = ownModelNonQuotaDeadline
					}
					if isForceResult {
						if ownModelNonQuotaDeadline.After(auth.forceCooldownUntil) {
							auth.forceCooldownUntil = ownModelNonQuotaDeadline
						}
						auth.forceCooldownSeeded = true
					}
					if cooldownSeq > auth.cooldownRecordedSeq {
						auth.cooldownRecordedSeq = cooldownSeq
					}
					if cooldownSeq > auth.nonQuotaCooldownRecordedSeq {
						auth.nonQuotaCooldownRecordedSeq = cooldownSeq
					}
				}
				if isTOSViolationResultError(result.Error) {
					auth.StatusMessage = "tos_violation"
					auth.Status = StatusDisabled
					auth.Disabled = true
					auth.Unavailable = true
					auth.NextRetryAfter = time.Time{}
					persistTOSViolationMetadata(auth, result.Error)
				} else {
					auth.Status = StatusError
				}
				updateAggregatedAvailability(auth, now)
			}
		} else {
			disableCooling := policy.DisableCooling
			if result.Error != nil && result.Error.Code == ErrorCodeForceCooldown {
				disableCooling = false
			}
			if auth.Disabled || auth.Status == StatusDisabled {
				// A disabled credential (operator action or terminal TOS) is
				// terminal until explicitly re-enabled; a late auth-level failure
				// must not overwrite its disabled state or arm a new cooldown.
			} else if !wasTerminalUnauthorized {
				promoteExpiredAuthCooldownWatermarks(auth, now)
				prevAuthCredActive := auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)
				prevAuthCredRecoverAt := auth.Quota.NextRecoverAt
				prevAuthCredSignals := maps.Clone(auth.Quota.cooldownSignals)
				isolatedModelAgg := result.CredentialScope && len(auth.ModelStates) > 0 && auth.Quota.Reason != "credential_quota"
				var savedModelAggQuota QuotaState
				if isolatedModelAgg {
					savedModelAggQuota = auth.Quota.Clone()
					authOwnRetry := auth.credentialRetryAfter
					if activeAuthForce := effectiveAuthForceUntil(auth); activeAuthForce.After(authOwnRetry) {
						authOwnRetry = activeAuthForce
					}
					auth.NextRetryAfter = authOwnRetry
					auth.Quota = QuotaState{
						ObservedAt: savedModelAggQuota.ObservedAt,
						Signals:    maps.Clone(savedModelAggQuota.Signals),
					}
				}
				prevAuthQuotaActive := auth.Quota.Exceeded && auth.Quota.Reason != "cloudflare challenge" && auth.Quota.NextRecoverAt.After(now)
				prevAuthRecoverAt := auth.Quota.NextRecoverAt
				prevAuthCooldownSignals := maps.Clone(auth.Quota.cooldownSignals)
				keptPriorAuthQuota := false
				if !disableCooling && statusCodeFromResult(result.Error) == 429 && prevAuthQuotaActive {
					if result.RetryAfter == nil {
						keptPriorAuthQuota = true
					} else {
						cooldown := *result.RetryAfter
						if cooldown < minQuotaCooldownFloor {
							cooldown = minQuotaCooldownFloor
						}
						if prevAuthRecoverAt.After(now.Add(cooldown).Round(0)) {
							keptPriorAuthQuota = true
						}
					}
				}
				ownAuthForceDeadline, ownAuthRetryDeadline := applyAuthFailureWithPolicy(auth, result.Error, result.RetryAfter, now, disableCooling, policy.TransientErrorCooldownSeconds)
				cooldownSeq := currentSeq()
				isQuota429 := !disableCooling &&
					statusCodeFromResult(result.Error) == 429 &&
					!isTransientRateLimitResultError(result.Error) &&
					!isCloudflareChallengeResultError(result.Error) &&
					!isCreditBalanceTooLowResultError(result.Error) &&
					!isInvalidGrantResultError(result.Error) &&
					auth.Quota.Exceeded
				if isQuota429 {
					auth.Quota.cooldownEvaluated = true
					if keptPriorAuthQuota {
						auth.Quota.cooldownSignals = prevAuthCooldownSignals
					} else if rejectedSignals := rejectedClaudeSignalsForCooldown(result.Provider, responseHeaders); len(rejectedSignals) > 0 {
						auth.Quota.cooldownSignals = rejectedSignals
					} else if prevAuthQuotaActive && auth.Quota.NextRecoverAt.Equal(prevAuthRecoverAt) {
						auth.Quota.cooldownSignals = prevAuthCooldownSignals
					} else {
						auth.Quota.cooldownSignals = nil
					}
					if !prevAuthQuotaActive {
						auth.quotaRecordedSeq = 0
						auth.QuotaObservedAt = time.Time{}
					}
					if cooldownSeq > auth.quotaRecordedSeq {
						auth.quotaRecordedSeq = cooldownSeq
					}
					if !result.ObservedAt.IsZero() {
						auth.QuotaObservedAt = laterTime(auth.QuotaObservedAt, result.ObservedAt)
					}
					if result.CredentialScope && !shouldSkipCredentialCooldown(result.Error) {
						auth.Quota.Reason = "credential_quota"
						if isForceCooldownError(result.Error) && ownAuthForceDeadline.After(auth.credQuotaForceUntil) {
							auth.credQuotaForceUntil = ownAuthForceDeadline
							auth.forceCooldownSeeded = true
						}
						credSignals := auth.Quota.cooldownSignals
						if prevAuthCredActive && (prevAuthCredRecoverAt.After(auth.Quota.NextRecoverAt) || result.RetryAfter == nil) {
							credSignals = prevAuthCredSignals
						}
						propagateCredentialQuotaToModelStatesLocked(auth, nil, auth.Quota.NextRecoverAt, auth.Quota.BackoffLevel, credSignals, prevAuthCredActive, prevAuthCredRecoverAt, now)
						for _, otherState := range auth.ModelStates {
							if otherState != nil && otherState.Status != StatusDisabled {
								if cooldownSeq > otherState.cooldownRecordedSeq {
									otherState.cooldownRecordedSeq = cooldownSeq
								}
								if cooldownSeq > otherState.credentialQuotaWrapSeq {
									otherState.credentialQuotaWrapSeq = cooldownSeq
								}
							}
						}
					}
				} else {
					if (result.CredentialScope || (AccountGroupKey(auth) != "" && len(auth.ModelStates) > 0)) && !disableCooling && !shouldSkipCredentialCooldown(result.Error) && !ownAuthRetryDeadline.IsZero() && ownAuthRetryDeadline.After(now) {
						if ownAuthRetryDeadline.After(auth.credentialRetryAfter) {
							auth.credentialRetryAfter = ownAuthRetryDeadline
						}
						if isRefreshClearableCredentialError(result.Error) {
							if ownAuthRetryDeadline.After(auth.authCredentialRebindUntil) {
								auth.authCredentialRebindUntil = ownAuthRetryDeadline
							}
						} else {
							if ownAuthRetryDeadline.After(auth.nonAuthCredentialRetryAfter) {
								auth.nonAuthCredentialRetryAfter = ownAuthRetryDeadline
								auth.nonAuthCredentialLastError = cloneError(result.Error)
							} else if auth.nonAuthCredentialLastError == nil {
								auth.nonAuthCredentialLastError = cloneError(result.Error)
							}
							if shouldRebindSessionAffinityOnError(result.Error) && ownAuthRetryDeadline.After(auth.nonAuthCredentialRebindUntil) {
								auth.nonAuthCredentialRebindUntil = ownAuthRetryDeadline
							}
						}
					}
					if isolatedModelAgg && !isCloudflareChallengeResultError(result.Error) && !isTOSViolationResultError(result.Error) {
						savedModelAggQuota.Signals = mergeQuotaObservation(auth.Quota, savedModelAggQuota).Signals
						applyCooldownFields(&auth.Quota, savedModelAggQuota)
						updateAggregatedAvailability(auth, now)
					}
					if ownAuthRetryDeadline.After(now) || ownAuthForceDeadline.After(now) {
						if cooldownSeq > auth.nonQuotaCooldownRecordedSeq {
							auth.nonQuotaCooldownRecordedSeq = cooldownSeq
						}
					}
				}
				if cooldownSeq > auth.cooldownRecordedSeq {
					auth.cooldownRecordedSeq = cooldownSeq
				}
			}
		}
	}

	if !result.Success && result.Error != nil && result.Error.Code == antigravityTerminalOAuthGrantCode &&
		strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") && authHasRefreshCredential(auth) {
		effect.terminalAntigravityGrant = true
		auth.RequiresSignIn = true
		auth.RenewalVerified = false
		auth.LastRenewalVerifiedAt = time.Time{}
		auth.RefreshError = cloneError(result.Error)
		auth.NextRefreshAfter = time.Time{}
		recordRejectedRefreshTokens(auth, result.Error)
		if auth.RenewalEventAt.IsZero() {
			auth.RenewalEventAt = now
		}
	}

	if rejectsToken {
		tokenToReject := result.AccessToken
		if tokenToReject == "" {
			tokenToReject = authAccessTokenForRequest(ctx, auth, result.Options.Headers)
		}
		_ = recordRejectedTokenOnAuth(auth, tokenToReject)
	}
	if wasTerminalUnauthorized {
		auth.Unavailable = true
		auth.Status = StatusError
		auth.NextRefreshAfter = time.Time{}
		auth.NextRetryAfter = time.Time{}
	} else if auth.Disabled || auth.Status == StatusDisabled {
		// A terminal TOS_VIOLATION already deactivated the credential inside
		// applyAuthFailureState; preserve that state instead of overwriting
		// it with a generic error status.
	} else if rejectsToken && authHasRefreshCredential(auth) {
		if auth.NextRefreshAfter.IsZero() {
			if lastRefreshedAt := auth.EffectiveLastRefreshedAt(); !lastRefreshedAt.IsZero() && now.Sub(lastRefreshedAt) < refreshFailureBackoff {
				auth.NextRefreshAfter = now.Add(refreshFailureBackoff)
			} else {
				auth.NextRefreshAfter = now
			}
		}
		effect.scheduleUnauthorizedRefresh = true
	}

	auth.Generation++
	auth.UpdatedAt = now

	if !result.SkipQuotaObservation {
		auth.Quota.ObserveResponseHeadersForProvider(result.Provider, responseHeaders, now)
		if modelState != nil {
			modelState.Quota.ObserveResponseHeadersForProvider(result.Provider, responseHeaders, now)
		}
	}

	if modelState != nil {
		modelState.LastObservedAt, modelState.QuotaResetAt = observed, reset
		if result.CredentialScope {
			modelState.UpdatedAt = modelExecution
			modelState.AccountEventAt = now
		} else {
			modelState.LastObservedAt = laterTime(observed, result.ObservedAt)
			if (result.Success || policy.QuotaFailure(result)) && (result.ObservedAt.IsZero() || result.ObservedAt.After(reset)) {
				modelState.QuotaResetFenceAt = laterTime(modelState.QuotaResetFenceAt, reset)
				modelState.QuotaResetAt = time.Time{}
			}
		}
	}
	if result.CredentialScope || effect.releasedCredentialQuota || (result.Success && hadAccountRetry && !auth.credentialRetryAfter.After(now)) {
		auth.CredentialObservedAt = laterTime(auth.CredentialObservedAt, result.ObservedAt)
	}
	effect.credentialScope = result.CredentialScope
	_, revalidateQuota := DevinQuotaRevalidateAt(auth, now)
	effect.recheckRefresh = revalidateQuota || effect.scheduleUnauthorizedRefresh || effect.terminalAntigravityGrant || wasDisabled != auth.Disabled
	return effect
}

func (m *Manager) updateSessionAffinity(result Result) {
	if m == nil {
		return
	}
	m.mu.RLock()
	sel := m.selector
	selGen := m.selectorGeneration.Load()
	m.mu.RUnlock()
	if affinity, ok := sel.(*SessionAffinitySelector); ok && affinity != nil {
		obs, okObs := affinity.onResultWithExplicitBinding(result)
		if okObs && obs != nil {
			if restorer := snapshotSessionBindingRestorer(m.snapshotPluginSchedulerRef()); restorer != nil {
				cacheRef := affinity.cache
				stillValid := func() bool {
					if m.selectorGeneration.Load() != selGen {
						return false
					}
					return cacheRef == nil || !cacheRef.isReleasedAfterForModel(obs.AuthID, obs.GuardedSessionIDs, obs.TouchEpoch, obs.Model, obs.Provider, obs.CallerScope)
				}
				restorer.ObserveSessionBindingCommitted(pluginapi.SessionBindingRestoreEvent{
					Kind:             pluginapi.SessionBindingRestoreEventCommitted,
					BindingKey:       obs.BindingKey,
					SessionKey:       obs.SessionKey,
					AliasSessionKeys: obs.AliasSessionKeys,
					Provider:         obs.Provider,
					Model:            obs.Model,
					AuthID:           obs.AuthID,
					AffinityTTL:      obs.AffinityTTL,
					ObservedAt:       obs.ObservedAt,
					ExpiresAt:        obs.ExpiresAt,
					HostStartedAt:    obs.HostStartedAt,
					CrossAccount:     obs.CrossAccount,
					Committed:        true,
				}, stillValid)
			}
		}
		return
	}
	if affinity, ok := sel.(interface {
		OnResult(Result)
	}); ok && affinity != nil {
		affinity.OnResult(result)
	}
}

func (m *Manager) recordExecutionResult(ctx context.Context, result Result, auth *Auth, ephemeral bool) {
	if auth != nil {
		if !result.accountIDCaptured {
			result.captureConfiguredAccountID(auth)
		}
		if result.CredentialVersion == 0 {
			result.CredentialVersion = auth.CredentialVersion
		}
		if result.RegistrationEpoch == 0 {
			result.RegistrationEpoch = auth.RegistrationEpoch
		}
		if result.AccessToken == "" {
			result.AccessToken = authAccessTokenForRequest(ctx, auth, result.Options.Headers)
		}
		if result.RefreshToken == "" {
			result.RefreshToken = authRefreshToken(auth)
		}
	}
	if !ephemeral {
		m.MarkResult(ctx, result)
		return
	}
	m.reportHomeResult(ctx, result, auth)
}

// reportHomeResult only observes a Home dispatch result and never updates local auth state.
func (m *Manager) reportHomeResult(ctx context.Context, result Result, auth *Auth) {
	if m == nil || result.AuthID == "" {
		return
	}
	if antigravityTargetRejected(result) {
		return
	}
	if model := antigravityResultModel(ctx, result); model != "" {
		result.Model = model
	}
	var snapshot *Auth
	if auth != nil {
		snapshot = auth.Clone()
	}
	if result.stateOnly {
		if result.Error != nil {
			publishHomeCredentialFailure(ctx, auth, result.Provider, result.Model, AccessTokenSHA256(auth), result.UsageFailure())
		}
	} else {
		if result.Success {
			recordRemoteUpstreamSuccess(ctx, snapshot, result.Provider, result.startedAt, time.Now())
		}
		m.hook.OnResult(ctx, result)
	}
	m.publishErrorEvent(result, snapshot)
	m.updateSessionAffinity(result)
	if !isCountTokensResult(result) {
		m.recordHomeSessionBinding(result)
	}
}

func (m *Manager) recordAvailabilityNeutralResult(ctx context.Context, result Result) {
	if result.AuthID == "" {
		return
	}

	if antigravityTargetRejected(result) {
		return
	}
	if model := antigravityResultModel(ctx, result); model != "" {
		result.Model = model
	}

	var authSnapshot *Auth
	var adopted, adoptedCooldown bool
	releaseMutation := m.lockAuthMutation(result.AuthID)
	defer releaseMutation()
	m.mu.Lock()
	if auth, ok := m.auths[result.AuthID]; ok && auth != nil {
		if isStaleExecutionResult(result, auth) {
			m.mu.Unlock()
			releaseMutation()
			m.hook.OnResult(ctx, result)
			m.publishErrorEvent(result, nil)
			return
		}
		now := time.Now()
		auth.recordRecentRequest(now, result.Success)
		if result.Success {
			auth.Success++
		} else {
			auth.Failed++
		}
		auth.Generation++
		auth.UpdatedAt = now
		adopted, adoptedCooldown, _ = m.persistLockedWithAdoption(WithCodexDiskOuterProtection(ctx), auth)
		authSnapshot = auth.Clone()
	}
	m.mu.Unlock()
	releaseMutation()
	if adopted && authSnapshot != nil {
		m.RefreshSchedulerEntry(authSnapshot.ID)
		m.queueRefreshReschedule(authSnapshot.ID)
	}
	if adoptedCooldown {
		m.persistCooldownStates(context.Background())
	}

	m.hook.OnResult(ctx, result)
	m.publishErrorEvent(result, authSnapshot)
}

func modelStateKey(auth *Auth, model string) string {
	if isCopilotAuth(auth) {
		// Keep restored route IDs intact until the Copilot catalog can resolve them.
		return strings.TrimSpace(model)
	}
	return canonicalModelKey(model)
}

func modelStateLookupKey(auth *Auth, model string) string {
	return strings.ToLower(modelStateKey(auth, model))
}

func existingModelState(auth *Auth, model string) *ModelState {
	model = canonicalModelKey(model)
	if auth == nil || model == "" || len(auth.ModelStates) == 0 {
		return nil
	}
	if UsesPublishedCredentialModels(auth.Provider) {
		keys := resolveAuthModelKeys(auth, model, auth.ModelStates, identityModelState)
		if keys.Legacy != "" && auth.ModelStates[keys.Current] != nil {
			return auth.ModelStates[keys.Current]
		}
	}
	if state, ok := auth.ModelStates[model]; ok && state != nil {
		return state
	}
	lookupKey := canonicalModelLookupKey(model)
	if lookupKey == "" {
		return nil
	}
	var matched *ModelState
	for stateModel, state := range auth.ModelStates {
		if state == nil || modelStateLookupKey(auth, stateModel) != lookupKey {
			continue
		}
		if matched == nil {
			matched = state
		} else {
			matched = mergeModelState(matched.Clone(), state)
		}
	}
	return matched
}

func ensureModelState(auth *Auth, model string) *ModelState {
	if auth != nil && UsesPublishedCredentialModels(auth.Provider) {
		keys := resolveAuthModelKeys(auth, model, auth.ModelStates, identityModelState)
		ConsolidateCredentialModelState(keys, auth.ModelStates, nil, modelQuotaResetAt)
	}
	return ensureStoredModelState(auth, model)
}

func ensureStoredModelState(auth *Auth, model string) *ModelState {
	model = modelStateKey(auth, model)
	if auth == nil || model == "" {
		return nil
	}
	normalizeModelStates(auth)
	if auth.ModelStates == nil {
		auth.ModelStates = make(map[string]*ModelState)
	}
	if state, ok := auth.ModelStates[model]; ok && state != nil {
		return state
	}
	lookupKey := modelStateLookupKey(auth, model)
	for stateModel, state := range auth.ModelStates {
		if modelStateLookupKey(auth, stateModel) == lookupKey && state != nil {
			return state
		}
	}
	state := &ModelState{Status: StatusActive}
	auth.ModelStates[model] = state
	return state
}

func normalizeModelStates(auth *Auth) bool {
	if auth == nil || len(auth.ModelStates) == 0 {
		return false
	}
	keys := make([]string, 0, len(auth.ModelStates))
	for model := range auth.ModelStates {
		keys = append(keys, model)
	}
	if len(keys) > 1 {
		sort.Strings(keys)
	}
	normalized := make(map[string]*ModelState, len(auth.ModelStates))
	keyByLookup := make(map[string]string, len(auth.ModelStates))
	changed := false
	for _, model := range keys {
		state := auth.ModelStates[model]
		modelKey := modelStateKey(auth, model)
		if modelKey == "" {
			modelKey = strings.TrimSpace(model)
		}
		if modelKey != model {
			changed = true
		}
		lookupKey := modelStateLookupKey(auth, modelKey)
		if lookupKey == "" {
			lookupKey = strings.ToLower(modelKey)
		}
		if existingKey, ok := keyByLookup[lookupKey]; ok {
			var existingClone *ModelState
			if normalized[existingKey] != nil {
				existingClone = normalized[existingKey].Clone()
			}
			merged := mergeModelState(existingClone, state)
			targetKey := existingKey
			if modelKey == lookupKey && existingKey != lookupKey {
				delete(normalized, existingKey)
				targetKey = modelKey
				keyByLookup[lookupKey] = targetKey
			}
			normalized[targetKey] = merged
			changed = true
			continue
		}
		keyByLookup[lookupKey] = modelKey
		normalized[modelKey] = state
	}
	if changed {
		auth.ModelStates = normalized
	}
	return changed
}

func mergeModelState(target, source *ModelState) *ModelState {
	if target == nil {
		return source
	}
	if source == nil {
		return target
	}

	preferred := target
	fallback := source
	if source.UpdatedAt.After(target.UpdatedAt) {
		preferred = source
		fallback = target
	}
	merged := ModelState{
		Status:         preferred.Status,
		StatusMessage:  preferred.StatusMessage,
		Unavailable:    target.Unavailable || source.Unavailable,
		NextRetryAfter: target.NextRetryAfter,
		LastError:      cloneError(preferred.LastError),
		Quota: QuotaState{
			Exceeded:          target.Quota.Exceeded || source.Quota.Exceeded,
			Reason:            preferred.Quota.Reason,
			NextRecoverAt:     target.Quota.NextRecoverAt,
			BackoffLevel:      target.Quota.BackoffLevel,
			cooldownEvaluated: target.Quota.cooldownEvaluated || source.Quota.cooldownEvaluated,
		},
		UpdatedAt:       target.UpdatedAt,
		AccountEventAt:  laterTime(target.AccountEventAt, source.AccountEventAt),
		LastObservedAt:  laterTime(target.LastObservedAt, source.LastObservedAt),
		QuotaObservedAt: laterTime(target.QuotaObservedAt, source.QuotaObservedAt),
		QuotaResetAt:    laterTime(target.QuotaResetAt, source.QuotaResetAt),
		NonQuota:        newestFailure(target.NonQuota, source.NonQuota),
	}
	merged.Quota = mergeQuotaObservation(merged.Quota, fallback.Quota)
	merged.Quota = mergeQuotaObservation(merged.Quota, preferred.Quota)
	if source.Quota.NextRecoverAt.After(target.Quota.NextRecoverAt) {
		merged.Quota.cooldownSignals = maps.Clone(source.Quota.cooldownSignals)
	} else if target.Quota.NextRecoverAt.After(source.Quota.NextRecoverAt) {
		merged.Quota.cooldownSignals = maps.Clone(target.Quota.cooldownSignals)
	} else if len(preferred.Quota.cooldownSignals) > 0 {
		merged.Quota.cooldownSignals = maps.Clone(preferred.Quota.cooldownSignals)
	} else if len(fallback.Quota.cooldownSignals) > 0 {
		merged.Quota.cooldownSignals = maps.Clone(fallback.Quota.cooldownSignals)
	}
	if source.NextRetryAfter.After(merged.NextRetryAfter) {
		merged.NextRetryAfter = source.NextRetryAfter
	}
	if source.Quota.NextRecoverAt.After(merged.Quota.NextRecoverAt) {
		merged.Quota.NextRecoverAt = source.Quota.NextRecoverAt
	}
	if source.Quota.BackoffLevel > merged.Quota.BackoffLevel {
		merged.Quota.BackoffLevel = source.Quota.BackoffLevel
	}
	if source.UpdatedAt.After(merged.UpdatedAt) {
		merged.UpdatedAt = source.UpdatedAt
	}
	// Keep the strongest cooldown watermark from either side so merging a
	// restored or alias-migrated state into a live auth cannot reopen the
	// stale-success race. Both sides stay zero across a process restart,
	// where restored cooldowns must remain clearable by any success.
	merged.cooldownRecordedSeq = target.cooldownRecordedSeq
	if source.cooldownRecordedSeq > merged.cooldownRecordedSeq {
		merged.cooldownRecordedSeq = source.cooldownRecordedSeq
	}
	merged.quotaRecordedSeq = max(target.quotaRecordedSeq, source.quotaRecordedSeq)
	merged.credentialQuotaWrapSeq = max(target.credentialQuotaWrapSeq, source.credentialQuotaWrapSeq)
	merged.nonQuotaCooldownRecordedSeq = max(target.nonQuotaCooldownRecordedSeq, source.nonQuotaCooldownRecordedSeq)
	preserveModelStateRecoveryWatermarks(&merged, target)
	preserveModelStateRecoveryWatermarks(&merged, source)
	merged.forceCooldownUntil = target.forceCooldownUntil
	if source.forceCooldownUntil.After(merged.forceCooldownUntil) {
		merged.forceCooldownUntil = source.forceCooldownUntil
	}
	merged.quotaForceCooldownUntil = target.quotaForceCooldownUntil
	if source.quotaForceCooldownUntil.After(merged.quotaForceCooldownUntil) {
		merged.quotaForceCooldownUntil = source.quotaForceCooldownUntil
	}
	merged.nonQuotaCooldownUntil = target.nonQuotaCooldownUntil
	if source.nonQuotaCooldownUntil.After(merged.nonQuotaCooldownUntil) {
		merged.nonQuotaCooldownUntil = source.nonQuotaCooldownUntil
	}
	merged.nonCapacityCooldownUntil = target.nonCapacityCooldownUntil
	if source.nonCapacityCooldownUntil.After(merged.nonCapacityCooldownUntil) {
		merged.nonCapacityCooldownUntil = source.nonCapacityCooldownUntil
	}
	merged.nonAuthNonQuotaCooldownUntil = target.nonAuthNonQuotaCooldownUntil
	if source.nonAuthNonQuotaCooldownUntil.After(merged.nonAuthNonQuotaCooldownUntil) {
		merged.nonAuthNonQuotaCooldownUntil = source.nonAuthNonQuotaCooldownUntil
	}
	merged.nonAuthNonCapacityCooldownUntil = target.nonAuthNonCapacityCooldownUntil
	if source.nonAuthNonCapacityCooldownUntil.After(merged.nonAuthNonCapacityCooldownUntil) {
		merged.nonAuthNonCapacityCooldownUntil = source.nonAuthNonCapacityCooldownUntil
	}
	merged.transientNotFoundUntil = target.transientNotFoundUntil
	if source.transientNotFoundUntil.After(merged.transientNotFoundUntil) {
		merged.transientNotFoundUntil = source.transientNotFoundUntil
	}
	merged.nonTransientNotFoundUntil = target.nonTransientNotFoundUntil
	merged.nonTransientNotFoundError = cloneError(target.nonTransientNotFoundError)
	if source.nonTransientNotFoundUntil.After(merged.nonTransientNotFoundUntil) {
		merged.nonTransientNotFoundUntil = source.nonTransientNotFoundUntil
		merged.nonTransientNotFoundError = cloneError(source.nonTransientNotFoundError)
	} else if merged.nonTransientNotFoundError == nil && source.nonTransientNotFoundError != nil {
		merged.nonTransientNotFoundError = cloneError(source.nonTransientNotFoundError)
	}
	merged.forceCooldownSeeded = target.forceCooldownSeeded || source.forceCooldownSeeded
	if merged.StatusMessage == "" {
		merged.StatusMessage = fallback.StatusMessage
	}
	if merged.LastError == nil {
		merged.LastError = cloneError(fallback.LastError)
	}
	if merged.Quota.Reason == "" {
		merged.Quota.Reason = fallback.Quota.Reason
	}
	if target.Status == StatusDisabled || source.Status == StatusDisabled {
		merged.Status = StatusDisabled
	} else if merged.Unavailable || merged.Quota.Exceeded {
		merged.Status = StatusError
	}
	// Reconcile the independent outcomes, not their account-covered deadlines.
	// An unwrapped execution competes with the other side's shadow. Success
	// follows observation order; overlapping failures retain the longer cooldown.
	targetWrapped := target.credentialQuotaPropagated || target.Quota.Reason == "credential_quota" || target.credentialQuotaShadow != nil
	sourceWrapped := source.credentialQuotaPropagated || source.Quota.Reason == "credential_quota" || source.credentialQuotaShadow != nil
	if targetWrapped || sourceWrapped {
		targetOwn, sourceOwn := target, source
		if targetWrapped {
			targetOwn = target.credentialQuotaShadow
		}
		if sourceWrapped {
			sourceOwn = source.credentialQuotaShadow
		}
		// LastObservedAt also includes diagnostics recorded beneath an account wrap.
		// Only a successful execution, ordered by UpdatedAt, can prove recovery.
		targetAt, sourceAt := target.UpdatedAt, source.UpdatedAt
		targetSuccess := targetOwn == nil && target.LastError == nil
		sourceSuccess := sourceOwn == nil && source.LastError == nil
		if targetOwn != nil {
			targetAt = targetOwn.UpdatedAt
			targetSuccess = targetOwn.Status == StatusActive && !targetOwn.Unavailable && !targetOwn.Quota.Exceeded && targetOwn.LastError == nil
		}
		if sourceOwn != nil {
			sourceAt = sourceOwn.UpdatedAt
			sourceSuccess = sourceOwn.Status == StatusActive && !sourceOwn.Unavailable && !sourceOwn.Quota.Exceeded && sourceOwn.LastError == nil
		}
		targetSuccess = targetSuccess && targetAt.After(target.QuotaResetAt)
		sourceSuccess = sourceSuccess && sourceAt.After(source.QuotaResetAt)
		independent := targetOwn
		if sourceAt.After(targetAt) {
			independent = sourceOwn
		}
		if sourceOwn != nil && sourceOwn.Unavailable && !targetSuccess {
			independent = sourceOwn
		}
		if targetOwn != nil && targetOwn.Unavailable && !sourceSuccess {
			independent = targetOwn
		}
		if targetOwn != nil && sourceOwn != nil && targetOwn.Unavailable && sourceOwn.Unavailable {
			targetUntil := laterTime(targetOwn.NextRetryAfter, effectiveModelForceUntil(targetOwn))
			sourceUntil := laterTime(sourceOwn.NextRetryAfter, effectiveModelForceUntil(sourceOwn))
			if targetUntil.After(sourceUntil) {
				independent = targetOwn
			} else if sourceUntil.After(targetUntil) {
				independent = sourceOwn
			}
			// Keep both model quota and non-quota layers beneath the account wrap.
			// The longest deadline chooses the displayed error, not the only layer.
			failure := independent
			independent = mergeModelState(targetOwn.cloneShallow(), sourceOwn.cloneShallow())
			independent.LastError = cloneError(failure.LastError)
			independent.StatusMessage = failure.StatusMessage
		}
		merged.credentialQuotaShadow = independent.cloneShallow()
		merged.credentialQuotaPropagated = target.credentialQuotaPropagated || source.credentialQuotaPropagated
	}
	*target = merged
	return target
}

func resetModelState(state *ModelState, now time.Time) {
	if state == nil {
		return
	}
	state.Unavailable = false
	state.Status = StatusActive
	state.StatusMessage = ""
	state.NextRetryAfter = time.Time{}
	state.LastError = nil
	applyCooldownFields(&state.Quota, QuotaState{})
	state.cooldownRecordedSeq = 0
	state.quotaRecordedSeq = 0
	state.credentialQuotaWrapSeq = 0
	state.nonQuotaCooldownRecordedSeq = 0
	state.forceCooldownUntil = time.Time{}
	state.quotaForceCooldownUntil = time.Time{}
	state.AccountEventAt = time.Time{}
	state.NonQuota = nil
	state.nonQuotaCooldownUntil = time.Time{}
	state.nonCapacityCooldownUntil = time.Time{}
	state.nonAuthNonQuotaCooldownUntil = time.Time{}
	state.nonAuthNonCapacityCooldownUntil = time.Time{}
	state.transientNotFoundUntil = time.Time{}
	state.nonTransientNotFoundUntil = time.Time{}
	state.nonTransientNotFoundError = nil
	state.credentialQuotaShadow = nil
	state.credentialQuotaPropagated = false
	state.UpdatedAt = now
}

func modelStateHasActiveModelQuota(state *ModelState, now time.Time) bool {
	if state == nil {
		return false
	}
	if state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota" {
		shadow := state.credentialQuotaShadow
		return shadow != nil && shadow.Quota.Exceeded && shadow.Quota.Reason == "quota" && shadow.Quota.NextRecoverAt.After(now)
	}
	return state.Quota.Exceeded && state.Quota.Reason == "quota" && state.Quota.NextRecoverAt.After(now)
}

func isModelStateActiveCooldown(state *ModelState, now time.Time) bool {
	if state == nil {
		return false
	}
	if state.Status == StatusDisabled {
		return true
	}
	if !state.NextRetryAfter.IsZero() && state.NextRetryAfter.After(now) {
		return true
	}
	if !state.Quota.NextRecoverAt.IsZero() && state.Quota.NextRecoverAt.After(now) {
		return true
	}
	if state.Quota.Exceeded && state.Quota.NextRecoverAt.IsZero() {
		return true
	}
	return false
}

func (m *Manager) registryModelsForAuthAndModel(auth *Auth, authID, modelKey string) []string {
	authID = strings.TrimSpace(authID)
	modelKey = strings.TrimSpace(modelKey)
	if authID == "" && auth != nil {
		authID = auth.ID
	}
	if auth == nil && m != nil && authID != "" {
		m.mu.RLock()
		auth = m.auths[authID]
		m.mu.RUnlock()
	}
	if authID == "" || modelKey == "" {
		return nil
	}

	targetCanonical := canonicalModelLookupKey(modelKey)
	supportedModels := registry.GetGlobalRegistry().GetModelsForClient(authID)
	if len(supportedModels) == 0 {
		return nil
	}

	out := make([]string, 0, len(supportedModels))
	seen := make(map[string]struct{}, len(supportedModels))

	for _, model := range supportedModels {
		if model == nil || strings.TrimSpace(model.ID) == "" {
			continue
		}
		regModelID := strings.TrimSpace(model.ID)
		stateKey := ""
		if m != nil {
			stateKey = m.selectionModelKeyForAuth(auth, regModelID)
		}
		if stateKey == "" {
			stateKey = canonicalModelKey(regModelID)
		}
		if canonicalModelLookupKey(stateKey) == targetCanonical {
			if _, exists := seen[regModelID]; !exists {
				seen[regModelID] = struct{}{}
				out = append(out, regModelID)
			}
		}
	}

	if len(out) == 0 {
		return nil
	}
	return out
}

func modelStateIsClean(state *ModelState) bool {
	if state == nil {
		return true
	}
	if state.Status != StatusActive {
		return false
	}
	if state.Unavailable || state.StatusMessage != "" || !state.NextRetryAfter.IsZero() || state.LastError != nil {
		return false
	}
	if state.Quota.Exceeded || state.Quota.Reason != "" || !state.Quota.NextRecoverAt.IsZero() || state.Quota.BackoffLevel != 0 {
		return false
	}
	return true
}

func updateAggregatedAvailability(auth *Auth, now time.Time) {
	if auth == nil {
		return
	}
	// A disabled credential (operator action or terminal TOS suspension) stays
	// unavailable regardless of sibling model states.
	if auth.Disabled || auth.Status == StatusDisabled {
		auth.Unavailable = true
		return
	}
	// A terminal unauthorized credential stays blocked until its tokens change.
	// Model-level results must not make it selectable again.
	if hasUnauthorizedAuthFailure(auth) {
		auth.Unavailable = true
		return
	}
	if !auth.credentialRetryAfter.IsZero() && !auth.credentialRetryAfter.After(now) {
		if nonQuotaSeq := authNonQuotaRecordedSeq(auth); nonQuotaSeq > auth.cooldownExpiredSeq {
			auth.cooldownExpiredSeq = nonQuotaSeq
		}
		auth.credentialRetryAfter = time.Time{}
	}
	if !auth.authCredentialRebindUntil.IsZero() && !auth.authCredentialRebindUntil.After(now) {
		auth.authCredentialRebindUntil = time.Time{}
	}
	if !auth.nonAuthCredentialRetryAfter.IsZero() && !auth.nonAuthCredentialRetryAfter.After(now) {
		auth.nonAuthCredentialRetryAfter = time.Time{}
		auth.nonAuthCredentialLastError = nil
	}
	if !auth.nonAuthCredentialRebindUntil.IsZero() && !auth.nonAuthCredentialRebindUntil.After(now) {
		auth.nonAuthCredentialRebindUntil = time.Time{}
	}
	if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
		auth.Unavailable = true
		if auth.NextRetryAfter.Before(auth.Quota.NextRecoverAt) {
			auth.NextRetryAfter = auth.Quota.NextRecoverAt
		}
		if activeAuthForce := effectiveAuthForceUntil(auth); activeAuthForce.After(now) && auth.NextRetryAfter.Before(activeAuthForce) {
			auth.NextRetryAfter = activeAuthForce
		}
		if auth.credentialRetryAfter.After(now) && auth.NextRetryAfter.Before(auth.credentialRetryAfter) {
			auth.NextRetryAfter = auth.credentialRetryAfter
		}
		if auth.nonQuotaCooldownUntil.After(now) && auth.NextRetryAfter.Before(auth.nonQuotaCooldownUntil) {
			auth.NextRetryAfter = auth.nonQuotaCooldownUntil
		}
		return
	}
	if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && !auth.Quota.NextRecoverAt.IsZero() && !auth.Quota.NextRecoverAt.After(now) {
		if quotaSeq := authQuotaWatermarkSeq(auth); quotaSeq > auth.quotaResetSeq {
			auth.quotaResetSeq = quotaSeq
		}
	}
	activeAuthForce := effectiveAuthForceUntil(auth)
	if !activeAuthForce.After(now) && !auth.forceCooldownUntil.IsZero() {
		if nonQuotaSeq := authNonQuotaRecordedSeq(auth); nonQuotaSeq > auth.cooldownExpiredSeq {
			auth.cooldownExpiredSeq = nonQuotaSeq
		}
		auth.forceCooldownUntil = time.Time{}
	}
	var models ModelAvailabilitySummary
	for _, state := range auth.ModelStates {
		models.Observe(state, now)
	}
	if !models.HasState {
		if activeAuthForce.After(now) {
			auth.Unavailable = true
			if auth.NextRetryAfter.Before(activeAuthForce) {
				auth.NextRetryAfter = activeAuthForce
			}
			return
		}
		if auth.credentialRetryAfter.After(now) {
			auth.Unavailable = true
			if auth.NextRetryAfter.Before(auth.credentialRetryAfter) {
				auth.NextRetryAfter = auth.credentialRetryAfter
			}
			return
		}
		if auth.nonQuotaCooldownUntil.After(now) {
			auth.Unavailable = true
			if auth.NextRetryAfter.Before(auth.nonQuotaCooldownUntil) {
				auth.NextRetryAfter = auth.nonQuotaCooldownUntil
			}
			return
		}
		clearAggregatedAvailability(auth)
		return
	}
	auth.Unavailable = models.Unavailable
	auth.NextRetryAfter = models.NextRetryAfter
	if activeAuthForce.After(now) {
		auth.Unavailable = true
		if auth.NextRetryAfter.Before(activeAuthForce) {
			auth.NextRetryAfter = activeAuthForce
		}
	}
	if auth.credentialRetryAfter.After(now) {
		auth.Unavailable = true
		if auth.NextRetryAfter.Before(auth.credentialRetryAfter) {
			auth.NextRetryAfter = auth.credentialRetryAfter
		}
	}
	if models.Quota.Exceeded {
		auth.Quota.Exceeded = true
		auth.Quota.Reason = models.Quota.Reason
		quotaRecover := models.Quota.NextRecoverAt
		if auth.Quota.NextRecoverAt.After(quotaRecover) {
			quotaRecover = auth.Quota.NextRecoverAt
		}
		auth.Quota.NextRecoverAt = quotaRecover
		auth.Quota.BackoffLevel = models.Quota.BackoffLevel
	} else if auth.Quota.Exceeded && auth.Quota.NextRecoverAt.After(now) && !isStaleGroupedModelQuotaAggregate(auth, now) {
		// Retain active auth-level quota cooldown
	} else {
		applyCooldownFields(&auth.Quota, QuotaState{})
	}
}

// isStaleGroupedModelQuotaAggregate reports whether a grouped credential holds a "quota" summary that no model state backs any more. Once a credential has model states its "quota" reason is only ever their aggregate, and keeping it would block releases across the account group.
func isStaleGroupedModelQuotaAggregate(auth *Auth, now time.Time) bool {
	return AccountGroupKey(auth) != "" && auth.Quota.Reason == "quota" && !auth.quotaForceCooldownUntil.After(now) && !effectiveAuthForceUntil(auth).After(now)
}

func clearAggregatedAvailability(auth *Auth) {
	if auth == nil {
		return
	}
	auth.Unavailable = false
	auth.NextRetryAfter = time.Time{}
	applyCooldownFields(&auth.Quota, QuotaState{})
}

func hasModelError(auth *Auth, now time.Time) bool {
	if auth == nil || len(auth.ModelStates) == 0 {
		return false
	}
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		if state.LastError != nil {
			return true
		}
		if state.Status == StatusError {
			if state.Unavailable && (state.NextRetryAfter.IsZero() || state.NextRetryAfter.After(now)) {
				return true
			}
		}
	}
	return false
}

func propagateCredentialQuotaToModelStatesLocked(auth *Auth, exclude *ModelState, credentialNext time.Time, backoffLevel int, credCooldownSignals map[string]string, prevAuthCredActive bool, prevAuthCredRecoverAt time.Time, now time.Time) {
	if auth == nil {
		return
	}
	for _, otherState := range auth.ModelStates {
		if otherState == nil || otherState == exclude || otherState.Status == StatusDisabled {
			continue
		}
		// Normalize a naturally expired wrap first (issue #6690) so a
		// stale marker cannot suppress snapshotting a fresh block.
		if (otherState.credentialQuotaPropagated || otherState.Quota.Reason == "credential_quota") &&
			!prevAuthCredActive {
			releaseModelWrap(otherState, now)
		}
		// On first wrap, preserve the sibling's independent layer
		// beneath the propagated credential quota (issue #6690):
		// a live own block is snapshotted; healthy/propagated-only
		// states get none. The marker keeps repeated propagation
		// from mistaking its own earlier layer for independence.
		alreadyPropagated := otherState.credentialQuotaPropagated ||
			otherState.Quota.Reason == "credential_quota"
		if !alreadyPropagated {
			if isModelStateActiveCooldown(otherState, now) && !isDevinQuotaExhaustionMessage(devinStateErrorText(otherState)) {
				otherState.credentialQuotaShadow = otherState.cloneShallow()
			} else {
				otherState.credentialQuotaShadow = nil
			}
		}
		otherState.credentialQuotaPropagated = true
		otherState.AccountEventAt = now
		otherState.Unavailable = true
		otherState.Status = StatusError
		otherQuotaNext := credentialNext
		otherSignals := credCooldownSignals
		if prevAuthCredActive && prevAuthCredRecoverAt.After(otherQuotaNext) {
			otherQuotaNext = prevAuthCredRecoverAt
		}
		if otherState.Quota.Exceeded && otherState.Quota.Reason != "cloudflare challenge" && otherState.Quota.NextRecoverAt.After(otherQuotaNext) {
			otherQuotaNext = otherState.Quota.NextRecoverAt
			otherSignals = maps.Clone(otherState.Quota.cooldownSignals)
		}
		otherRetryAfter := otherQuotaNext
		// Propagation only extends a sibling's still-live
		// per-model deadline; it never shortens one.
		if !otherState.NextRetryAfter.IsZero() && otherState.NextRetryAfter.After(otherRetryAfter) {
			otherRetryAfter = otherState.NextRetryAfter
		}
		otherState.NextRetryAfter = otherRetryAfter
		applyCooldownFields(&otherState.Quota, QuotaState{
			Exceeded:        true,
			Reason:          "credential_quota",
			NextRecoverAt:   otherQuotaNext,
			BackoffLevel:    backoffLevel,
			cooldownSignals: otherSignals,
		})
	}
}

func clearAuthStateOnSuccess(auth *Auth, now time.Time) {
	if auth == nil {
		return
	}
	if auth.Disabled || auth.Status == StatusDisabled {
		auth.Unavailable = true
		return
	}
	if hasUnauthorizedAuthFailure(auth) {
		auth.Unavailable = true
		return
	}
	for _, state := range auth.ModelStates {
		if state == nil || state.Status == StatusDisabled {
			continue
		}
		if state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota" {
			releaseModelWrap(state, now)
		}
	}
	clearTOSViolationMetadata(auth)
	clearClaudeAccountOnHoldMetadata(auth)
	auth.Unavailable = false
	auth.Status = StatusActive
	auth.StatusMessage = ""
	applyCooldownFields(&auth.Quota, QuotaState{})
	auth.LastError = nil
	auth.NextRetryAfter = time.Time{}
	auth.cooldownRecordedSeq = 0
	auth.quotaRecordedSeq = 0
	auth.nonQuotaCooldownRecordedSeq = 0
	auth.forceCooldownUntil = time.Time{}
	auth.quotaForceCooldownUntil = time.Time{}
	auth.credQuotaForceUntil = time.Time{}
	auth.credentialRetryAfter = time.Time{}
	auth.authCredentialRebindUntil = time.Time{}
	auth.nonAuthCredentialRetryAfter = time.Time{}
	auth.nonAuthCredentialLastError = nil
	auth.nonAuthCredentialRebindUntil = time.Time{}
	auth.nonQuotaCooldownUntil = time.Time{}
	auth.transientNotFoundUntil = time.Time{}
	auth.nonTransientNotFoundUntil = time.Time{}
	auth.nonTransientNotFoundError = nil
	auth.UpdatedAt = now
}

// isAuthActiveCooldown reports whether the auth carries a still-live
// auth-level cooldown recorded without a model key.
func isAuthActiveCooldown(auth *Auth, now time.Time) bool {
	if auth == nil || auth.Disabled || auth.Status == StatusDisabled {
		return false
	}
	if !auth.NextRetryAfter.IsZero() && auth.NextRetryAfter.After(now) {
		return true
	}
	if !auth.Quota.NextRecoverAt.IsZero() && auth.Quota.NextRecoverAt.After(now) {
		return true
	}
	if auth.Quota.Exceeded && auth.Quota.NextRecoverAt.IsZero() {
		return true
	}
	return false
}

func cloneError(err *Error) *Error {
	if err == nil {
		return nil
	}
	return err.Clone()
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func statusCodeFromError(err error) int {
	if err == nil {
		return 0
	}
	type statusCoder interface {
		StatusCode() int
	}
	var sc statusCoder
	if errors.As(err, &sc) && sc != nil {
		return sc.StatusCode()
	}
	return 0
}

func errorCodeFromError(err error) string {
	if err == nil {
		return ""
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil && strings.TrimSpace(authErr.Code) != "" {
		return strings.TrimSpace(authErr.Code)
	}
	type errorCoder interface {
		ErrorCode() string
	}
	var ec errorCoder
	if errors.As(err, &ec) && ec != nil {
		return strings.TrimSpace(ec.ErrorCode())
	}
	return ""
}

func isRequestScopedError(err error) bool {
	if err == nil || isCredentialScopedError(err) {
		return false
	}
	// A preserved terminal response belongs to this request unless the executor
	// explicitly classifies the rejection as safe to retry on another credential.
	if isRequestTerminatedError(err) {
		return true
	}
	requestErr, ok := errors.AsType[cliproxyexecutor.RequestScopedError](err)
	return ok && requestErr != nil && requestErr.IsRequestScoped()
}

// IsStreamTruncatedError reports whether err is a locally synthesized failure
// for an accepted upstream stream that ended without a terminal frame.
func IsStreamTruncatedError(err error) bool {
	return isStreamTruncatedError(err)
}

// isStreamTruncatedError reports locally synthesized failures for accepted
// upstream streams that ended without a terminal frame. Unlike a received
// HTTP refusal, the generation was already submitted upstream.
func isStreamTruncatedError(err error) bool {
	if err == nil || isCredentialScopedError(err) {
		return false
	}
	truncatedErr, ok := errors.AsType[cliproxyexecutor.StreamTruncatedError](err)
	if ok && truncatedErr != nil && truncatedErr.IsStreamTruncated() {
		return true
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil && authErr.Code == streamTruncatedErrorCode {
		return true
	}
	return false
}

func isStreamTruncatedResultError(err *Error) bool {
	return err != nil && err.Code == streamTruncatedErrorCode
}

// ResultErrorFromError classifies an execution or transport error into an auth.Error
// while preserving lifecycle and transient transport classifications so MarkResult
// does not cool credentials on client cancellations or network drops.
func ResultErrorFromError(err error) *Error {
	return resultErrorFromError(err)
}

func resultErrorFromError(err error) *Error {
	if err == nil {
		return nil
	}
	if terminal, ok := errors.AsType[antigravity.TerminalOAuthGrantError](err); ok {
		return &Error{Code: antigravityTerminalOAuthGrantCode, Message: terminal.Error(), HTTPStatus: http.StatusUnauthorized}
	}
	if _, rejected := errors.AsType[antigravityTargetRejectedError](err); rejected {
		return &Error{Code: antigravityTargetRejectedCode, Message: err.Error(), HTTPStatus: statusCodeFromError(err)}
	}
	var sourceErr *Error
	var resultErr *Error
	if errors.As(err, &sourceErr) && sourceErr != nil {
		resultErr = cloneError(sourceErr)
	} else {
		resultErr = &Error{Message: err.Error()}
	}
	if resultErr.Code == "" {
		resultErr.Code = errorCodeFromError(err)
	}
	if resultErr.HTTPStatus == 0 {
		resultErr.HTTPStatus = statusCodeFromError(err)
	}
	if resultErr.Code == "" && isAlternateTokenUnauthorizedError(err) {
		resultErr.Code = ErrorCodeAlternateTokenUnauthorized
	}
	if resultErr.Code == "" && isUnclassifiedUnauthorizedError(err) {
		resultErr.Code = ErrorCodeUnclassifiedUnauthorized
	}
	if resultErr.Code == "" && isTerminalUnauthorizedError(err) {
		resultErr.Code = ErrorCodeTerminalUnauthorized
	}
	type tosMetadataProvider interface {
		TOSAppealMetadata() map[string]string
	}
	var tmp tosMetadataProvider
	if errors.As(err, &tmp) && tmp != nil {
		if meta := tmp.TOSAppealMetadata(); len(meta) > 0 {
			resultErr.Metadata = meta
		}
	}
	switch {
	case isCredentialScopedError(err):
		// A credential-scoped failure always stays on the credential quota path;
		// normalize conflicting model-only or cooldown-skipping codes so MarkResult
		// cannot downgrade whole-credential exhaustion.
		switch strings.ToLower(strings.TrimSpace(resultErr.Code)) {
		case transientRateLimitErrorCode,
			requestScopedErrorCode,
			streamTruncatedErrorCode,
			connectionLifecycleErrorCode,
			transientTransportErrorCode:
			resultErr.Code = credentialQuotaErrorCode
		}
	case isStreamTruncatedError(err):
		// Preserve the local truncation classification alongside the public
		// 502 status so MarkResult can skip credential cooldown.
		resultErr.Code = streamTruncatedErrorCode
	case isTransientRateLimitError(err):
		// Preserve the transient capacity classification alongside the public
		// 429 status so MarkResult cools only the reporting model until the
		// provider retry hint instead of recording quota exhaustion.
		resultErr.Code = transientRateLimitErrorCode
	case isExplicitModelNotFoundError(err, ""):
		if resultErr.Code == "" || resultErr.Code == requestScopedErrorCode {
			resultErr.Code = "model_not_found"
		}
	case isRequestScopedError(err) || isRequestInvalidError(err):
		// Prefer true request-scoped faults (including Claude OAuth cancellation)
		// over the broader connection-lifecycle classification.
		resultErr.Code = requestScopedErrorCode
	case isConfiguredTLSHandshakeTimeoutError(err):
		// An internal TLS establishment deadline is a transient transport
		// failure, not a caller-owned context lifecycle event.
		if resultErr.Code == "" || resultErr.Code == transientTransportErrorCode {
			resultErr.Code = transientTransportErrorCode
		}
	case isConnectionLifecycleError(err):
		// Preserve lifecycle classification for MarkResult without making the error
		// request-scoped (which would also stop credential fallback).
		if resultErr.Code == "" || resultErr.Code == connectionLifecycleErrorCode {
			resultErr.Code = connectionLifecycleErrorCode
		}
	case isTransientTransportError(err):
		if resultErr.Code == "" || resultErr.Code == transientTransportErrorCode {
			resultErr.Code = transientTransportErrorCode
		}
	}
	return resultErr
}

// shouldSkipCredentialCooldown reports failures that must not mark auth/model cooling.
// Connection lifecycle is intentionally separate from request_scoped so transport
// drops do not also stop credential rotation via isRequestInvalidError.
func isAlternateTokenUnauthorizedResultError(err *Error) bool {
	return err != nil && err.Code == ErrorCodeAlternateTokenUnauthorized
}

func isUnclassifiedUnauthorizedResultError(err *Error) bool {
	return err != nil && err.Code == ErrorCodeUnclassifiedUnauthorized
}

func isImageGenerationDisabledResultError(err *Error) bool {
	return err != nil && err.Code == ErrorCodeImageGenerationDisabled
}

func isImageGenerationDisabledError(err error) bool {
	authErr, ok := errors.AsType[*Error](err)
	return ok && isImageGenerationDisabledResultError(authErr)
}

func shouldSkipCredentialCooldown(err *Error) bool {
	if err != nil {
		switch err.Code {
		case ErrorCodeForceCooldown:
			return false
		case antigravityTerminalOAuthGrantCode:
			return true
		}
	}
	return isRequestScopedResultError(err) ||
		isImageGenerationDisabledResultError(err) ||
		isConnectionLifecycleResultError(err) ||
		isTransientTransportResultError(err) ||
		isStreamTruncatedResultError(err) ||
		isAlternateTokenUnauthorizedResultError(err) ||
		isUnclassifiedUnauthorizedResultError(err)
}

// isConnectionLifecycleError reports transport/session lifecycle failures that must
// not cool credentials: client cancellation and WebSocket/HTTP/2 close/EOF disconnects.
func isConnectionLifecycleError(err error) bool {
	if err == nil {
		return false
	}
	// Typed WebSocket close codes are an unambiguous connection lifecycle signal.
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) && closeErr != nil {
		switch closeErr.Code {
		case websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseAbnormalClosure:
			return true
		}
	}
	// Credential/auth/quota statuses must never be reclassified from response text.
	if statusCodeFromError(err) != 0 {
		return false
	}
	if isConfiguredTLSHandshakeTimeoutError(err) {
		return false
	}
	// Client abort and request-scoped timeouts are not credential faults.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return isConnectionLifecycleMessage(err.Error())
}

func isConnectionLifecycleResultError(err *Error) bool {
	if err == nil {
		return false
	}
	if err.Code == connectionLifecycleErrorCode {
		return true
	}
	if err.Code == transientTransportErrorCode {
		return false
	}
	// Message fallback only when no HTTP status is attached, so 401/429/5xx
	// response bodies cannot suppress credential cooldown.
	if statusCodeFromResult(err) != 0 {
		return false
	}
	return isConnectionLifecycleMessage(err.Message)
}

func isConnectionLifecycleMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" {
		return false
	}
	switch lower {
	case "context canceled", "context deadline exceeded", "eof", "unexpected eof":
		return true
	}
	// gorilla/websocket CloseError.Error() and common wrappers.
	if strings.Contains(lower, "websocket: close 1000") ||
		strings.Contains(lower, "websocket: close 1001") ||
		strings.Contains(lower, "websocket: close 1006") {
		return true
	}
	// Wrapped transport disconnects (e.g. "read tcp ...: unexpected EOF").
	if strings.Contains(lower, "unexpected eof") || isHTTP2ClosedConnectionMessage(lower) {
		return true
	}
	return false
}

func isHTTP2ClosedConnectionMessage(lower string) bool {
	// x/net/http2 keeps these errors unexported; allow common wrappers such as url.Error.
	return strings.Contains(lower, "http2: client connection force closed via clientconn.close") ||
		strings.Contains(lower, "http2: client conn is closed")
}

// isConfiguredTLSHandshakeTimeoutError identifies the typed internal
// establishment deadline produced by the configured TLS handshake bound.
// Delegating to the shared executor predicate ensures classification is
// based on error identity rather than message text and that any
// caller-owned context error outside a configured-timeout subtree wins.
func isConfiguredTLSHandshakeTimeoutError(err error) bool {
	if err == nil || statusCodeFromError(err) != 0 {
		return false
	}
	return cliproxyexecutor.IsConfiguredTLSHandshakeTimeoutError(err)
}

// isTransientTransportError reports pre-HTTP dial/TLS/DNS/reset failures that
// should retry under request-retry without cooling the selected credential.
func isTransientTransportError(err error) bool {
	if err == nil {
		return false
	}
	// HTTP-status failures stay on the credential/status retry path.
	if statusCodeFromError(err) != 0 {
		return false
	}
	if isConfiguredTLSHandshakeTimeoutError(err) {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr != nil && (dnsErr.IsTimeout || dnsErr.IsTemporary || dnsErr.Timeout()) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr != nil && netErr.Timeout() {
		return true
	}
	if isTransientSyscallError(err) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr != nil {
		return true
	}
	return isTransientTransportMessage(err.Error())
}

func isTransientTransportResultError(err *Error) bool {
	if err == nil {
		return false
	}
	if err.Code == transientTransportErrorCode {
		return true
	}
	if statusCodeFromResult(err) != 0 {
		return false
	}
	// Once an error has been reduced to a Result message, typed identity is
	// no longer available. An explicit transient code assigned by
	// resultErrorFromError is authoritative for configured handshake
	// timeouts; matching text alone must not promote an external or
	// caller-owned deadline that happens to use the same phrase.
	if strings.Contains(strings.ToLower(err.Message), "tls handshake timeout") {
		return false
	}
	return isTransientTransportMessage(err.Message)
}

func isTransientSyscallError(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ECONNABORTED,
		syscall.ETIMEDOUT, syscall.EHOSTUNREACH, syscall.ENETUNREACH, syscall.EPIPE:
		return true
	default:
		return false
	}
}

func isTransientTransportMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" {
		return false
	}
	switch {
	case strings.Contains(lower, "tls: tls handshake"),
		strings.Contains(lower, "tls handshake timeout"),
		strings.Contains(lower, "wsarecv"),
		strings.Contains(lower, "wsasend"),
		strings.Contains(lower, "a connection attempt failed"),
		strings.Contains(lower, "connection refused"),
		strings.Contains(lower, "connection reset"),
		strings.Contains(lower, "i/o timeout"),
		strings.Contains(lower, "no such host"),
		strings.Contains(lower, "server misbehaving"),
		strings.Contains(lower, "network is unreachable"),
		strings.Contains(lower, "no route to host"),
		strings.Contains(lower, "broken pipe"),
		strings.Contains(lower, "connection aborted"),
		strings.Contains(lower, "use of closed network connection"),
		strings.Contains(lower, "unexpected eof"),
		isHTTP2ClosedConnectionMessage(lower):
		return true
	default:
		return false
	}
}

func isUnauthorizedError(err error) bool {
	if err == nil || codex.IsRefreshPreSendError(err) {
		return false
	}
	if statusCodeFromError(err) == http.StatusUnauthorized {
		return true
	}
	raw := strings.ToLower(err.Error())
	return strings.Contains(raw, "status 401") || strings.Contains(raw, "401 unauthorized") || strings.Contains(raw, "(401)")
}

func hasUnauthorizedAuthFailure(auth *Auth) bool {
	if auth == nil || auth.LastError == nil {
		return false
	}
	if auth.Unavailable && auth.Status == StatusError && auth.NextRefreshAfter.IsZero() && auth.NextRetryAfter.IsZero() &&
		(auth.LastError.StatusCode() == http.StatusUnauthorized || strings.EqualFold(auth.LastError.Code, "unauthorized")) {
		return true
	}
	return false
}

// HasUnauthorizedAuthFailure reports whether the auth has a terminal unauthorized error
// with no pending refresh scheduled.
func HasUnauthorizedAuthFailure(auth *Auth) bool {
	return hasUnauthorizedAuthFailure(auth)
}

func hasDisabledInvalidGrantFailure(auth *Auth) bool {
	if auth == nil {
		return false
	}
	isDisabled := auth.Disabled || auth.Status == StatusDisabled
	if !isDisabled {
		return false
	}
	if auth.LastError != nil && (isInvalidGrantResultError(auth.LastError) || isInvalidGrantErrorMessage(auth.LastError.Message) || isInvalidGrantErrorMessage(auth.LastError.Code)) {
		return true
	}
	return false
}

// HasDisabledInvalidGrantFailure reports whether the auth is disabled and has encountered an invalid_grant error.
func HasDisabledInvalidGrantFailure(auth *Auth) bool {
	return hasDisabledInvalidGrantFailure(auth)
}

var (
	renewalURLPattern          = regexp.MustCompile(`(?i)https?://[^\s"'<>\\]+`)
	renewalJWTPattern          = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)?\b`)
	renewalSecretKVPattern     = regexp.MustCompile(`(?i)\b(access_token|refresh_token|id_token|client_secret|code_verifier|code_challenge|authorization)\s*([=:]|"\s*:\s*")\s*(?:(?:bearer|basic|token)\s+)?([^\s"&',}\\]+)`)
	renewalOAuthParamPatten    = regexp.MustCompile(`(?i)(?:[?&]|\b)(code|state)=([^\s"&',}\\]+)`)
	renewalEscapedParamPattern = regexp.MustCompile(`(?i)(code|state)%3[dD]([^\s"&',}\\%]+)`)
	renewalJSONStatePattern    = regexp.MustCompile(`(?i)("state"\s*:\s*)"([^"]*)(?:"|$)`)
	renewalJSONCodePattern     = regexp.MustCompile(`(?i)("code"\s*:\s*)"([^"]*)(?:"|$)`)
	renewalBearerPattern       = regexp.MustCompile(`(?i)\bBearer\s+[^\s"',}\\]+`)
)

func isKnownSafeOAuthErrorCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "refresh_outcome_unknown",
		"refresh_token_reused",
		"refresh_token_expired",
		"refresh_token_invalidated",
		"token_revoked",
		"invalid_grant",
		"invalid_client",
		"invalid_request",
		"invalid_request_error",
		"unauthorized",
		"rate_limit_exceeded",
		"insufficient_quota",
		"billing_hard_limit_reached",
		"account_deactivated",
		claudeAccountOnHoldCode,
		"context_length_exceeded",
		"server_error",
		"service_unavailable",
		"bad_gateway",
		"model_not_found":
		return true
	default:
		return false
	}
}

// SanitizeRenewalMessage strips URLs, bearer tokens, JWTs, OAuth codes/states, and secret fields from diagnostic messages.
func SanitizeRenewalMessage(raw string) string {
	return sanitizeRenewalMessage(raw)
}

func redactRenewalPatterns(in string) string {
	out := renewalURLPattern.ReplaceAllString(in, "[redacted-url]")
	out = renewalJWTPattern.ReplaceAllString(out, "[redacted-token]")
	out = renewalBearerPattern.ReplaceAllString(out, "Bearer [redacted]")
	out = renewalSecretKVPattern.ReplaceAllString(out, "${1}=[redacted]")
	if strings.Contains(out, "ya29.") || strings.Contains(out, "1//") || strings.Contains(out, "sk-") || strings.Contains(strings.ToLower(out), "plt=") {
		out = internalutil.RedactCredentialSecretsWith(out, "[redacted-token]", "[redacted]")
	}
	out = renewalOAuthParamPatten.ReplaceAllString(out, "${1}=[redacted]")
	out = renewalEscapedParamPattern.ReplaceAllString(out, "${1}=[redacted]")
	out = renewalJSONStatePattern.ReplaceAllString(out, `${1}"[redacted]"`)
	out = renewalJSONCodePattern.ReplaceAllStringFunc(out, func(match string) string {
		sub := renewalJSONCodePattern.FindStringSubmatch(match)
		if len(sub) == 3 && isKnownSafeOAuthErrorCode(sub[2]) && strings.HasSuffix(match, `"`) {
			return match
		}
		if len(sub) >= 2 {
			return sub[1] + `"[redacted]"`
		}
		return `"code":"[redacted]"`
	})
	return out
}

func sanitizeRenewalMessage(raw string) string {
	// Redact secrets on the full input BEFORE truncation so secrets straddling the truncation boundary cannot leak.
	preRedacted := redactRenewalPatterns(raw)
	out := internallogging.SafeDiagnosticForLog(preRedacted)
	return redactRenewalPatterns(out)
}

func isTerminalRefreshGrantMessage(message string) bool {
	lower := strings.ToLower(message)
	for _, token := range []string{
		"refresh_outcome_unknown",
		"refresh_token_reused",
		"refresh_token_expired",
		// Anthropic returns {"error": "invalid_grant", "error_description": "Refresh token expired"}.
		"refresh token expired",
		"refresh_token_invalidated",
		"token_revoked",
		"invalid_client",
	} {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

// ClaudeAccountOnHoldErrorCode is the canonical error code for Anthropic OAuth
// Trust & Safety account hold / restricted account responses.
const ClaudeAccountOnHoldErrorCode = "account_on_hold"

const (
	antigravityTerminalOAuthGrantCode = "antigravity_terminal_oauth_grant"
	claudeAccountOnHoldCode           = ClaudeAccountOnHoldErrorCode
	claudeAccountOnHoldDisabledReason = ClaudeAccountOnHoldErrorCode
)

// IsClaudeAccountOnHoldOAuthBody reports whether an Anthropic OAuth error payload
// carries a structured JSON invalid_grant rejection due to an account hold or restriction.
func IsClaudeAccountOnHoldOAuthBody(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	jsonPart := trimmed
	if idx := strings.IndexByte(trimmed, '{'); idx >= 0 {
		jsonPart = strings.TrimSpace(trimmed[idx:])
		if !ojson.Valid(jsonPart) {
			if lastBrace := strings.LastIndexByte(jsonPart, '}'); lastBrace > 0 {
				jsonPart = strings.TrimSpace(jsonPart[:lastBrace+1])
			}
		}
	}
	if !ojson.Valid(jsonPart) || !strings.HasPrefix(jsonPart, "{") {
		return false
	}
	errRes := ojson.Get(jsonPart, "error")
	if !errRes.Exists() || errRes.Type != ojson.String || !strings.EqualFold(strings.TrimSpace(errRes.String()), "invalid_grant") {
		return false
	}
	descRes := ojson.Get(jsonPart, "error_description")
	if descRes.Exists() && descRes.Type == ojson.String && strings.EqualFold(strings.TrimSpace(descRes.String()), claudeAccountOnHoldCode) {
		return true
	}
	uriRes := ojson.Get(jsonPart, "error_uri")
	if uriRes.Exists() && uriRes.Type == ojson.String {
		return isClaudeRestrictedErrorURI(uriRes.String())
	}
	return false
}

func isClaudeRestrictedErrorURI(rawURI string) bool {
	trimmed := strings.TrimSpace(rawURI)
	if trimmed == "" {
		return false
	}
	parsed, errParse := url.Parse(trimmed)
	if errParse != nil || parsed == nil {
		return false
	}
	if !strings.EqualFold(parsed.Scheme, "https") || !strings.EqualFold(parsed.Hostname(), "claude.ai") {
		return false
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return false
	}
	path := strings.ToLower(parsed.Path)
	return path == "/restricted" || strings.HasPrefix(path, "/restricted/")
}

func isClaudeAccountOnHoldRefreshError(auth *Auth, err error) bool {
	if err == nil || codex.IsRefreshPreSendError(err) {
		return false
	}
	if auth != nil && !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return false
	}
	status := statusCodeFromError(err)
	if status != 0 && status != http.StatusBadRequest {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(errorCodeFromError(err)), claudeAccountOnHoldCode) {
		return true
	}
	return IsClaudeAccountOnHoldOAuthBody(err.Error())
}

func isClaudeAccountOnHoldResultError(err *Error) bool {
	if err == nil {
		return false
	}
	status := statusCodeFromResult(err)
	if status != 0 && status != http.StatusBadRequest {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(err.Code), claudeAccountOnHoldCode)
}

func isTerminalRefreshError(auth *Auth, err error) bool {
	if err == nil || codex.IsRefreshPreSendError(err) {
		return false
	}
	var partErr interface {
		OuterRefreshError() error
		SIWCRefreshError() error
	}
	if errors.As(err, &partErr) && partErr != nil {
		return isTerminalRefreshError(auth, partErr.OuterRefreshError()) ||
			isTerminalRefreshError(auth, partErr.SIWCRefreshError())
	}
	if auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		_, terminal := errors.AsType[antigravity.TerminalOAuthGrantError](err)
		return terminal || statusCodeFromError(err) == http.StatusUnauthorized
	}
	if isClaudeAccountOnHoldRefreshError(auth, err) {
		return true
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil && isTerminalRefreshGrantMessage(authErr.Code) {
		return true
	}
	if isUnauthorizedError(err) || isTerminalRefreshGrantMessage(err.Error()) {
		return true
	}
	if auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") && isInvalidGrantError(err) {
		return true
	}
	return false
}

func terminalRefreshErrorCode(message string, statusCode int) string {
	lower := strings.ToLower(message)
	for _, code := range []string{
		"refresh_outcome_unknown",
		"refresh_token_reused",
		"refresh_token_expired",
		"refresh_token_invalidated",
		"token_revoked",
		"invalid_client",
	} {
		if strings.Contains(lower, code) {
			return code
		}
	}
	if strings.Contains(lower, "refresh token expired") {
		return "refresh_token_expired"
	}
	if isInvalidGrantErrorMessage(lower) {
		return "invalid_grant"
	}
	if statusCode == http.StatusUnauthorized {
		return "unauthorized"
	}
	return "refresh_failed"
}

func sanitizeRenewalError(auth *Auth, err error) *Error {
	if err == nil {
		return nil
	}
	var partErr interface {
		OuterRefreshError() error
		SIWCRefreshError() error
	}
	if errors.As(err, &partErr) && partErr != nil {
		outerErr := partErr.OuterRefreshError()
		siwcErr := partErr.SIWCRefreshError()
		if outerErr != nil && isTerminalRefreshError(auth, outerErr) {
			err = outerErr
		} else if siwcErr != nil && isTerminalRefreshError(auth, siwcErr) {
			err = siwcErr
		}
	}
	raw := err.Error()
	accountOnHold := isClaudeAccountOnHoldRefreshError(auth, err)
	statusCode := statusCodeFromError(err)
	if statusCode == 0 {
		if isUnauthorizedError(err) {
			statusCode = http.StatusUnauthorized
		} else if accountOnHold || isInvalidGrantError(err) || isTerminalRefreshGrantMessage(raw) {
			statusCode = http.StatusBadRequest
		}
	}
	terminal := isTerminalRefreshError(auth, err)
	code := terminalRefreshErrorCode(raw, statusCode)
	var existingAuthErr *Error
	if errors.As(err, &existingAuthErr) && existingAuthErr != nil && isKnownSafeOAuthErrorCode(existingAuthErr.Code) {
		code = strings.ToLower(strings.TrimSpace(existingAuthErr.Code))
	}
	if accountOnHold {
		code = claudeAccountOnHoldCode
	}
	if _, ok := errors.AsType[antigravity.TerminalOAuthGrantError](err); ok {
		code = antigravityTerminalOAuthGrantCode
	}
	sanitized := &Error{
		Code:       code,
		Message:    sanitizeRenewalMessage(raw),
		HTTPStatus: statusCode,
		Retryable:  !terminal,
	}
	applyTypedRefreshClassification(sanitized, err)
	return sanitized
}

func refreshErrorFromError(err error) *Error {
	if err == nil {
		return nil
	}
	statusCode := statusCodeFromError(err)
	if statusCode == 0 && isUnauthorizedError(err) {
		statusCode = http.StatusUnauthorized
	}
	authErr := &Error{Message: sanitizeRenewalMessage(err.Error()), HTTPStatus: statusCode}
	if statusCode == http.StatusUnauthorized {
		authErr.Code = "unauthorized"
		authErr.Retryable = false
	}
	applyTypedRefreshClassification(authErr, err)
	return authErr
}

// isTypedValidationRequiredError reports whether err carries a trusted typed
// 403 validation_required marker rather than unstructured error text.
func isTypedValidationRequiredError(err error) bool {
	if err == nil || statusCodeFromError(err) != http.StatusForbidden {
		return false
	}
	type validationRequiredMarker interface {
		IsValidationRequired() bool
	}
	var marker validationRequiredMarker
	if errors.As(err, &marker) && marker != nil && marker.IsValidationRequired() {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(errorCodeFromError(err)), "validation_required")
}

// copyTrustedTOSMetadata copies operator-facing TOS appeal metadata from
// trusted executor interfaces or typed auth errors onto dst without touching
// the sanitized public error message.
func copyTrustedTOSMetadata(dst *Error, src error) {
	if dst == nil || src == nil {
		return
	}
	type tosMetadataProvider interface {
		TOSAppealMetadata() map[string]string
	}
	var tmp tosMetadataProvider
	if errors.As(src, &tmp) && tmp != nil {
		if meta := tmp.TOSAppealMetadata(); len(meta) > 0 {
			if dst.Metadata == nil {
				dst.Metadata = make(map[string]string, len(meta))
			}
			for key, value := range meta {
				if trimmed := strings.TrimSpace(value); trimmed != "" {
					dst.Metadata[key] = trimmed
				}
			}
		}
	}
	var sourceErr *Error
	if errors.As(src, &sourceErr) && sourceErr != nil && len(sourceErr.Metadata) > 0 {
		for _, key := range []string{antigravityTOSAppealURLMetaKey, antigravityTOSAppealTextMetaKey} {
			if trimmed := strings.TrimSpace(sourceErr.Metadata[key]); trimmed != "" {
				if dst.Metadata == nil {
					dst.Metadata = make(map[string]string, 2)
				}
				if _, exists := dst.Metadata[key]; !exists {
					dst.Metadata[key] = trimmed
				}
			}
		}
	}
}

// applyTypedRefreshClassification preserves trusted typed classifications
// (403 tos_violation + appeal metadata, 403 validation_required, and safe
// machine-readable ErrorCode values) on refresh LastError / RefreshError
// without reintroducing raw upstream bodies or secrets into Message.
func applyTypedRefreshClassification(dst *Error, src error) {
	if dst == nil || src == nil {
		return
	}
	statusCode := dst.HTTPStatus
	if statusCode == 0 {
		statusCode = statusCodeFromError(src)
	}
	if statusCode == http.StatusForbidden {
		if isTypedTOSViolationError(src) {
			dst.Code = "tos_violation"
			dst.HTTPStatus = http.StatusForbidden
			dst.Retryable = false
			copyTrustedTOSMetadata(dst, src)
			return
		}
		if isTypedValidationRequiredError(src) {
			dst.Code = "validation_required"
			dst.HTTPStatus = http.StatusForbidden
			return
		}
	}
	if dst.Code == "" || dst.Code == "refresh_failed" {
		if typedCode := strings.ToLower(strings.TrimSpace(errorCodeFromError(src))); typedCode != "" {
			if isKnownSafeOAuthErrorCode(typedCode) ||
				typedCode == ErrorCodeTerminalUnauthorized ||
				typedCode == ErrorCodeAlternateTokenUnauthorized ||
				typedCode == ErrorCodeUnclassifiedUnauthorized ||
				typedCode == ErrorCodeAntigravityTOSPoolPaused ||
				typedCode == ErrorCodeTransientTransport {
				dst.Code = typedCode
			}
		}
	}
}

func retryAfterFromError(err error) *time.Duration {
	if err == nil {
		return nil
	}
	// An exhausted Home round owns the aggregated multi-credential deadline
	// for scheduling just as it does for response headers.
	var exhausted *homeRetryRoundExhaustedError
	if errors.As(err, &exhausted) && exhausted != nil {
		// The aggregate owns this error even when RetryAfter() is nil: nil
		// encodes an explicit zero (immediate) or absent aggregate and must
		// not be replaced by the last attempt's positive hint. Callers that
		// need the immediate signal consult retryNow / the aggregate first.
		return exhausted.RetryAfter()
	}
	// A locally trusted deadline outranks any hint on the wrapped error so a
	// re-recorded terminal error cannot reintroduce a stale upstream value.
	if trusted := trustedRetryAfterFromError(err); trusted != nil {
		return trusted
	}
	type retryAfterProvider interface {
		RetryAfter() *time.Duration
	}
	var rap retryAfterProvider
	if !errors.As(err, &rap) || rap == nil {
		return nil
	}
	// An expired trusted wrapper reports a negative remaining time; natural
	// expiry is not an invalid provider hint, so fall through to the wrapped
	// error's own hint instead of surfacing the negative value.
	switch rap.(type) {
	case *poolCooldownTerminalError, *poolRetryAfterError, *trustedRetryAfterError:
		if inner := errors.Unwrap(err); inner != nil {
			return retryAfterFromError(inner)
		}
		return nil
	}
	retryAfter := rap.RetryAfter()
	if retryAfter == nil {
		return nil
	}
	value := *retryAfter
	return &value
}

// isTransientRateLimitError reports a transient per-model capacity/admission
// 429 whose quota is not exhausted. The classification travels through the
// shared executor contract, so only executors that explicitly vouch for the
// failure opt out of quota cooldown handling.
func isTransientRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	// A credential-scoped failure always stays on the quota path; a transient
	// classification must never downgrade whole-credential exhaustion.
	if isCredentialScopedError(err) {
		return false
	}
	transientErr, ok := errors.AsType[cliproxyexecutor.TransientRateLimitError](err)
	if ok && transientErr != nil && transientErr.IsTransientRateLimit() {
		return true
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil && authErr.Code == transientRateLimitErrorCode {
		return true
	}
	return false
}

func isTransientRateLimitResultError(err *Error) bool {
	return err != nil && err.Code == transientRateLimitErrorCode
}

func isCredentialScopedError(err error) bool {
	if err == nil {
		return false
	}
	type credentialScopedProvider interface {
		IsCredentialScoped() bool
	}
	var csp credentialScopedProvider
	if errors.As(err, &csp) && csp != nil && csp.IsCredentialScoped() {
		return true
	}
	return strings.EqualFold(errorCodeFromError(err), credentialQuotaErrorCode)
}

func statusCodeFromResult(err *Error) int {
	if err == nil {
		return 0
	}
	return err.StatusCode()
}

func isModelSupportErrorMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" {
		return false
	}
	patterns := [...]string{
		"model_not_supported",
		"requested model is not supported",
		"requested model is unsupported",
		"requested model is unavailable",
		"model is not supported",
		"model not supported",
		"unsupported model",
		"model unavailable",
		"not available for your plan",
		"not available for your account",
	}
	for _, pattern := range patterns {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

func isModelSupportError(err error) bool {
	if err == nil {
		return false
	}
	if isExplicitModelNotFoundError(err, "") {
		return true
	}
	status := statusCodeFromError(err)
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity && status != http.StatusNotFound {
		return false
	}
	return isModelSupportErrorMessage(err.Error())
}

func isInvalidGrantErrorMessage(message string) bool {
	return strings.Contains(strings.ToLower(message), "invalid_grant")
}

func isInvalidGrantError(err error) bool {
	if err == nil || codex.IsRefreshPreSendError(err) {
		return false
	}
	if !isInvalidGrantErrorMessage(err.Error()) {
		return false
	}
	status := statusCodeFromError(err)
	if status == http.StatusBadRequest || status == http.StatusUnauthorized || status == 0 {
		return true
	}
	return false
}

func isInvalidGrantResultError(err *Error) bool {
	if err == nil {
		return false
	}
	if !isInvalidGrantErrorMessage(err.Code) && !isInvalidGrantErrorMessage(err.Message) {
		return false
	}
	status := statusCodeFromResult(err)
	if status == http.StatusBadRequest || status == http.StatusUnauthorized || status == 0 {
		return true
	}
	return false
}

func isCreditBalanceTooLowError(err error) bool {
	if err == nil {
		return false
	}
	status := statusCodeFromError(err)
	if clienterror.IsCreditBalanceTooLow(status, err) {
		return true
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil && authErr.Message != "" {
		return clienterror.IsCreditBalanceTooLow(status, errors.New(authErr.Message))
	}
	return false
}

func isCreditBalanceTooLowResultError(err *Error) bool {
	if err == nil {
		return false
	}
	status := statusCodeFromResult(err)
	if clienterror.IsCreditBalanceTooLow(status, err) {
		return true
	}
	if err.Message != "" {
		return clienterror.IsCreditBalanceTooLow(status, errors.New(err.Message))
	}
	return false
}

func isModelSupportResultError(err *Error) bool {
	if err == nil {
		return false
	}
	if isExplicitModelNotFoundError(err, "") {
		return true
	}
	status := statusCodeFromResult(err)
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity && status != http.StatusNotFound {
		return false
	}
	return isModelSupportErrorMessage(err.Message)
}

func isCloudflareChallengeErrorMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	return strings.Contains(lower, "challenge-platform") ||
		strings.Contains(lower, "cf-mitigated") ||
		strings.Contains(lower, "cloudflare challenge") ||
		(strings.Contains(lower, "just a moment") && strings.Contains(lower, "cloudflare"))
}

// isCloudflareChallengeError checks whether err is a Cloudflare bot/waf challenge.
// Cloudflare challenges are served with HTTP 403. HTTP status >= 500 indicates an
// upstream gateway/origin failure (such as 520-526 origin errors) and takes precedence
// over challenge classification.
func isCloudflareChallengeError(err error) bool {
	if err == nil {
		return false
	}
	if status := statusCodeFromError(err); status >= 500 {
		return false
	}
	return isCloudflareChallengeErrorMessage(err.Error())
}

// isCloudflareChallengeResultError checks whether err is a Cloudflare bot/waf challenge.
// Responses with HTTP status >= 500 represent upstream gateway/origin failures
// (such as Cloudflare 520-526) and are excluded from challenge classification.
func isCloudflareChallengeResultError(err *Error) bool {
	if err == nil {
		return false
	}
	if status := statusCodeFromResult(err); status >= 500 {
		return false
	}
	return isCloudflareChallengeErrorMessage(err.Message)
}

// isTOSViolationResultError reports whether the failure is a terminal Antigravity
// Terms-of-Service suspension (403 PERMISSION_DENIED + ErrorInfo reason=
// TOS_VIOLATION). The executor marks these via the tos_violation error code so
// the credential is deactivated instead of cooled; sibling credentials are not
// hammered during an automated sweep.
// isRefreshClearableCredentialError reports whether a credential-scoped non-429
// failure is an ordinary auth/grant error that an OAuth token refresh may clear.
func isRefreshClearableCredentialError(err *Error) bool {
	if err == nil || isForceCooldownError(err) || strings.EqualFold(strings.TrimSpace(err.Code), ErrorCodeTerminalUnauthorized) {
		return false
	}
	return isUnauthorizedError(err) || isInvalidGrantResultError(err)
}

func isTOSViolationResultError(err *Error) bool {
	if err == nil {
		return false
	}
	return statusCodeFromResult(err) == http.StatusForbidden &&
		strings.EqualFold(strings.TrimSpace(err.Code), "tos_violation")
}

func (m *Manager) antigravityRefreshPolicy(auth *Auth) RefreshPolicy {
	if m == nil || auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		return RefreshPolicy{}
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	return RefreshPolicyForConfig(cfg)
}

func skipAntigravityTOSRefreshEnabled(cfg *internalconfig.Config) bool {
	return cfg != nil && cfg.Antigravity.SkipRefreshOnTOSViolation
}

func (m *Manager) skipAntigravityTOSRefresh() bool {
	if m == nil {
		return false
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	return skipAntigravityTOSRefreshEnabled(cfg)
}

const (
	antigravityTOSDisabledReasonKey = "disabled_reason"
	antigravityTOSDisabledReason    = "TOS_VIOLATION"
	antigravityTOSViolationMetaKey  = "tos_violation"
	antigravityTOSAppealURLMetaKey  = "tos_appeal_url"
	antigravityTOSAppealTextMetaKey = "tos_appeal_url_text"
)

func authMetadataBool(auth *Auth, key string) bool {
	if auth == nil || auth.Metadata == nil {
		return false
	}
	switch value := auth.Metadata[key].(type) {
	case bool:
		return value
	case string:
		return strings.EqualFold(strings.TrimSpace(value), "true")
	default:
		return false
	}
}

// isStructuredAntigravityTOSPayload reports whether raw carries a structured
// Google RPC 403 PERMISSION_DENIED error (HTTP 403 or gRPC code 7) containing
// a google.rpc.ErrorInfo detail with reason=TOS_VIOLATION. Non-403 HTTP
// statuses and unstructured text mentioning "TOS_VIOLATION" return false.
func isStructuredAntigravityTOSPayload(httpStatus int, raw string) bool {
	if httpStatus != 0 && httpStatus != http.StatusForbidden {
		return false
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	if idx := strings.IndexAny(trimmed, "{["); idx > 0 {
		trimmed = strings.TrimSpace(trimmed[idx:])
	}
	if !ojson.Valid(trimmed) {
		return false
	}
	if strings.HasPrefix(trimmed, "[") {
		first := ojson.Get(trimmed, "0")
		if !first.Exists() || !first.IsObject() || first.Raw == "" {
			return false
		}
		trimmed = first.Raw
	}
	errObj := ojson.Get(trimmed, "error")
	if !errObj.Exists() || !errObj.IsObject() {
		return false
	}
	codeRes := errObj.Get("code")
	if !codeRes.Exists() || codeRes.Type != ojson.Number {
		return false
	}
	rpcCode := int(codeRes.Int())
	if (rpcCode != http.StatusForbidden && rpcCode != 7) || float64(rpcCode) != codeRes.Float() {
		return false
	}
	statusRes := errObj.Get("status")
	if !statusRes.Exists() || statusRes.Type != ojson.String {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(statusRes.String()), "PERMISSION_DENIED") {
		return false
	}
	details := errObj.Get("details")
	if !details.Exists() || !details.IsArray() {
		return false
	}
	matched := false
	details.ForEach(func(_, detail ojson.Result) bool {
		if !detail.IsObject() {
			return true
		}
		if strings.TrimSpace(detail.Get("@type").String()) != "type.googleapis.com/google.rpc.ErrorInfo" {
			return true
		}
		if antigravity.IsTOSViolationReason(detail.Get("reason").String()) {
			matched = true
			return false
		}
		return true
	})
	return matched
}

// hasAntigravityTOSViolation reports whether an Antigravity credential is
// currently suspended or in error due to 403 TOS_VIOLATION. Classification
// relies strictly on explicit persisted metadata, canonical tos_violation
// error/status markers, or a structured Google RPC 403 PERMISSION_DENIED
// ErrorInfo payload with reason=TOS_VIOLATION.
func hasAntigravityTOSViolation(auth *Auth) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		return false
	}
	isDisabled := auth.Disabled || auth.Status == StatusDisabled
	if !isDisabled && auth.Status == StatusActive {
		return false
	}
	if antigravity.IsTOSViolationReason(authMetadataString(auth, antigravityTOSDisabledReasonKey)) ||
		authMetadataBool(auth, antigravityTOSViolationMetaKey) {
		return true
	}
	if isDisabled {
		if authMetadataString(auth, antigravityTOSAppealURLMetaKey) != "" || authMetadataString(auth, antigravityTOSAppealTextMetaKey) != "" {
			return true
		}
	}
	lastErrHTTPStatus := 0
	if auth.LastError != nil {
		lastErrHTTPStatus = auth.LastError.HTTPStatus
		if isTOSViolationResultError(auth.LastError) && (lastErrHTTPStatus == 0 || lastErrHTTPStatus == http.StatusForbidden) {
			return true
		}
		if isStructuredAntigravityTOSPayload(lastErrHTTPStatus, auth.LastError.Message) {
			return true
		}
	}
	statusMsg := strings.TrimSpace(auth.StatusMessage)
	if strings.EqualFold(statusMsg, "tos_violation") && (lastErrHTTPStatus == 0 || lastErrHTTPStatus == http.StatusForbidden) {
		return true
	}
	if isStructuredAntigravityTOSPayload(lastErrHTTPStatus, statusMsg) {
		return true
	}
	return false
}

func (m *Manager) shouldSkipAntigravityTOSRefresh(auth *Auth) bool {
	if !m.skipAntigravityTOSRefresh() {
		return false
	}
	return hasAntigravityTOSViolation(auth)
}

func (m *Manager) rescheduleAntigravityRefreshLoop() {
	if m == nil {
		return
	}
	m.mu.RLock()
	loop := m.refreshLoop
	if loop == nil {
		m.mu.RUnlock()
		return
	}
	ids := make([]string, 0)
	for id, auth := range m.auths {
		if auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
			ids = append(ids, id)
		}
	}
	m.mu.RUnlock()
	for _, id := range ids {
		loop.queueReschedule(id)
	}
}

// persistTOSViolationMetadata persists an explicit disabled_reason=TOS_VIOLATION
// marker on the credential record so process restarts preserve TOS state even
// when Google omits appeal_url metadata, and copies any appeal metadata from err.
func persistTOSViolationMetadata(auth *Auth, err *Error) {
	if auth == nil {
		return
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata[antigravityTOSDisabledReasonKey] = antigravityTOSDisabledReason
	if err == nil || len(err.Metadata) == 0 {
		return
	}
	for key, value := range err.Metadata {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			auth.Metadata[key] = trimmed
		}
	}
}

// clearTOSViolationMetadata removes persisted TOS deactivation metadata when a
// credential is re-enabled or recovers to active state.
func clearTOSViolationMetadata(auth *Auth) bool {
	if auth == nil || auth.Metadata == nil {
		return false
	}
	changed := false
	if antigravity.IsTOSViolationReason(authMetadataString(auth, antigravityTOSDisabledReasonKey)) {
		delete(auth.Metadata, antigravityTOSDisabledReasonKey)
		changed = true
	}
	for _, key := range []string{antigravityTOSViolationMetaKey, antigravityTOSAppealURLMetaKey, antigravityTOSAppealTextMetaKey} {
		if _, exists := auth.Metadata[key]; exists {
			delete(auth.Metadata, key)
			changed = true
		}
	}
	return changed
}

// HasClaudeAccountOnHoldDisabled reports whether a Claude OAuth credential is
// disabled due to an Anthropic account_on_hold / restricted rejection.
func HasClaudeAccountOnHoldDisabled(auth *Auth) bool {
	return hasClaudeAccountOnHoldDisabled(auth)
}

func hasClaudeAccountOnHoldDisabled(auth *Auth) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return false
	}
	if !auth.Disabled && auth.Status != StatusDisabled {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(authMetadataString(auth, antigravityTOSDisabledReasonKey)), claudeAccountOnHoldDisabledReason) {
		return true
	}
	if isClaudeAccountOnHoldResultError(auth.RefreshError) || isClaudeAccountOnHoldResultError(auth.LastError) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(auth.StatusMessage), claudeAccountOnHoldCode)
}

// persistClaudeAccountOnHoldMetadata records explicit disabled metadata so
// process restarts preserve the account_on_hold disablement and skip refreshes.
func persistClaudeAccountOnHoldMetadata(auth *Auth) {
	if auth == nil {
		return
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["disabled"] = true
	auth.Metadata[antigravityTOSDisabledReasonKey] = claudeAccountOnHoldDisabledReason
}

// clearClaudeAccountOnHoldMetadata removes the persisted account_on_hold
// disabled_reason marker when a credential is re-enabled or recovers.
func clearClaudeAccountOnHoldMetadata(auth *Auth) bool {
	if auth == nil || auth.Metadata == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(authMetadataString(auth, antigravityTOSDisabledReasonKey)), claudeAccountOnHoldDisabledReason) {
		delete(auth.Metadata, antigravityTOSDisabledReasonKey)
		return true
	}
	return false
}

func nextCloudflareCooldown(backoffLevel int, disableCooling bool, now time.Time) (time.Time, int) {
	var next time.Time
	if !disableCooling {
		cooldown, nextLevel := nextQuotaCooldown(backoffLevel, disableCooling)
		if cooldown < 10*time.Second {
			cooldown = 10 * time.Second
		}
		if cooldown > 0 {
			next = now.Add(cooldown)
		}
		backoffLevel = nextLevel
	}
	return next, backoffLevel
}

func isRequestScopedNotFoundResultError(err *Error) bool {
	if err == nil || statusCodeFromResult(err) != http.StatusNotFound {
		return false
	}
	return clienterror.IsItemNotPersisted(err.Message)
}

func isRequestScopedResultError(err *Error) bool {
	if err == nil {
		return false
	}
	if IsRequestScopedFeedback(err) {
		return true
	}
	return isRequestInvalidError(err)
}

func isCountTokensEndpointNotFoundError(err error, requestedModel string) bool {
	if err == nil {
		return false
	}
	baseModel := thinking.ParseSuffix(requestedModel).ModelName
	if isExplicitModelNotFoundError(err, baseModel) {
		return false
	}
	status := statusCodeFromError(err)
	if status == http.StatusNotFound {
		return true
	}
	if isCredentialScopedError(err) || isCloudflareChallengeError(err) || isInvalidGrantError(err) || isCreditBalanceTooLowError(err) || isModelSupportErrorMessage(err.Error()) {
		return false
	}
	switch status {
	case http.StatusNotImplemented:
		return true
	case 0:
		return isCountTokensUnsupportedErrorCode(errorCodeFromError(err)) || errors.Is(err, errors.ErrUnsupported)
	default:
		return false
	}
}

func isCountTokensUnsupportedErrorCode(value string) bool {
	normalized := strings.NewReplacer("-", "_", " ", "_").Replace(strings.ToLower(strings.TrimSpace(value)))
	switch normalized {
	case "not_implemented",
		"count_tokens_unsupported",
		"count_tokens_not_supported",
		"unsupported_operation",
		"unsupported_capability",
		"method_not_implemented":
		return true
	default:
		return false
	}
}

func isResponsesCompactRequest(opts cliproxyexecutor.Options) bool {
	return opts.Alt == "responses/compact"
}

func isResponsesCompactRequestFaultError(opts cliproxyexecutor.Options, err error) bool {
	if !isResponsesCompactRequest(opts) || err == nil {
		return false
	}
	if isCredentialScopedError(err) || isCloudflareChallengeError(err) || isInvalidGrantError(err) || isCreditBalanceTooLowError(err) {
		return false
	}
	status := statusCodeFromError(err)
	if clienterror.IsRequestFault(status, err) {
		return true
	}
	switch status {
	case http.StatusBadRequest,
		http.StatusNotFound,
		http.StatusMethodNotAllowed,
		http.StatusConflict,
		http.StatusRequestEntityTooLarge,
		http.StatusUnprocessableEntity,
		http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

func isResponsesCompactAvailabilityNeutralError(opts cliproxyexecutor.Options, err error, resultErr *Error) bool {
	if !isResponsesCompactRequest(opts) {
		return false
	}
	if resultErr != nil && resultErr.Code == ErrorCodeForceCooldown {
		return false
	}
	if isCredentialScopedError(err) || isCloudflareChallengeError(err) || isInvalidGrantError(err) || isCreditBalanceTooLowError(err) {
		return false
	}
	if resultErr != nil && (isCloudflareChallengeResultError(resultErr) || isInvalidGrantResultError(resultErr) || isCreditBalanceTooLowResultError(resultErr)) {
		return false
	}
	status := statusCodeFromError(err)
	if status == 0 && resultErr != nil {
		status = statusCodeFromResult(resultErr)
	}
	if status == http.StatusUnauthorized || status == http.StatusPaymentRequired || status == http.StatusForbidden || status == http.StatusTooManyRequests {
		return false
	}
	return true
}

func isExplicitModelNotFoundError(err error, requestedModel string) bool {
	if err == nil {
		return false
	}
	if isModelNotFoundIdentifier(errorCodeFromError(err)) {
		return true
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil {
		if isModelNotFoundIdentifier(authErr.Code) || isStructuredModelNotFoundError(authErr.Message, requestedModel) || isStructuredModelNotFoundError(authErr.Error(), requestedModel) {
			return true
		}
	} else if isStructuredModelNotFoundError(err.Error(), requestedModel) {
		return true
	}

	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		for _, nested := range wrapped.Unwrap() {
			if isExplicitModelNotFoundError(nested, requestedModel) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return isExplicitModelNotFoundError(wrapped.Unwrap(), requestedModel)
	}
	return false
}

func isStructuredModelNotFoundError(message, requestedModel string) bool {
	var payload any
	if errJSON := json.Unmarshal([]byte(strings.TrimSpace(message)), &payload); errJSON != nil {
		return false
	}
	return containsStructuredModelNotFound(payload, requestedModel)
}

func containsStructuredModelNotFound(value any, requestedModel string) bool {
	switch typed := value.(type) {
	case map[string]any:
		notFoundType := false
		exactModelReference := false
		for key, item := range typed {
			text, isString := item.(string)
			if isString {
				switch strings.ToLower(strings.TrimSpace(key)) {
				case "code":
					if isModelNotFoundIdentifier(text) {
						return true
					}
				case "type":
					if isModelNotFoundIdentifier(text) {
						return true
					}
					notFoundType = notFoundType || isNotFoundErrorIdentifier(text)
				case "error", "message", "detail", "error_description", "title":
					if isExplicitModelNotFoundMessage(text, requestedModel) {
						return true
					}
					exactModelReference = exactModelReference || isExactRequestedModelReference(text, requestedModel)
				}
			}
			switch item.(type) {
			case map[string]any, []any:
				if containsStructuredModelNotFound(item, requestedModel) {
					return true
				}
			}
		}
		return notFoundType && exactModelReference
	case []any:
		for _, item := range typed {
			if text, isString := item.(string); isString && isExplicitModelNotFoundMessage(text, requestedModel) {
				return true
			}
			if containsStructuredModelNotFound(item, requestedModel) {
				return true
			}
		}
	}
	return false
}

func isModelNotFoundIdentifier(value string) bool {
	candidate := strings.ToLower(strings.TrimSpace(value))
	if fragment := strings.LastIndex(candidate, "#"); fragment >= 0 && fragment+1 < len(candidate) {
		candidate = candidate[fragment+1:]
	} else {
		if query := strings.Index(candidate, "?"); query >= 0 {
			candidate = candidate[:query]
		}
		candidate = strings.TrimRight(candidate, "/")
		if separator := strings.LastIndexAny(candidate, "/:"); separator >= 0 {
			candidate = candidate[separator+1:]
		}
	}
	normalized := strings.NewReplacer("-", "_", " ", "_").Replace(candidate)
	switch normalized {
	case "model_not_found", "model_not_found_error", "unknown_model", "model_does_not_exist", "model_not_exist":
		return true
	default:
		return false
	}
}

func isNotFoundErrorIdentifier(value string) bool {
	normalized := strings.NewReplacer("-", "_", " ", "_").Replace(strings.ToLower(strings.TrimSpace(value)))
	return normalized == "not_found" || normalized == "not_found_error"
}

func isExplicitModelNotFoundMessage(message, requestedModel string) bool {
	lower := strings.Trim(strings.ToLower(strings.TrimSpace(message)), " .!;\t\r\n")
	if lower == "" {
		return false
	}
	if strings.Contains(lower, "in request") || strings.Contains(lower, "in body") || strings.Contains(lower, "request body") {
		return false
	}
	normalized := strings.NewReplacer("-", "_").Replace(lower)
	if strings.Contains(normalized, "model_not_found") || strings.Contains(normalized, "unknown_model") {
		return true
	}
	for _, prefix := range []string{"no such model", "unknown model"} {
		if lower != prefix && !strings.HasPrefix(lower, prefix+" ") && !strings.HasPrefix(lower, prefix+":") {
			continue
		}
		remainder := strings.TrimSpace(strings.TrimPrefix(lower, prefix))
		remainder = strings.TrimSpace(strings.TrimPrefix(remainder, ":"))
		if remainder == "" {
			return true
		}
		missingSuffix, matches := trimRequestedModelReference(remainder, requestedModel)
		return matches && missingSuffix == ""
	}
	for _, prefix := range []string{"the requested model", "requested model", "the model", "model"} {
		if lower != prefix && !strings.HasPrefix(lower, prefix+" ") && !strings.HasPrefix(lower, prefix+":") {
			continue
		}
		remainder := strings.TrimSpace(strings.TrimPrefix(lower, prefix))
		remainder = strings.TrimSpace(strings.TrimPrefix(remainder, ":"))
		if isMissingModelPhrase(remainder) {
			return true
		}
		missingSuffix, matches := trimRequestedModelReference(remainder, requestedModel)
		return matches && isMissingModelPhrase(missingSuffix)
	}
	return false
}

func isExactRequestedModelReference(message, requestedModel string) bool {
	lower := strings.Trim(strings.ToLower(strings.TrimSpace(message)), " .!;\t\r\n")
	for _, prefix := range []string{"the requested model", "requested model", "the model", "model"} {
		if lower != prefix && !strings.HasPrefix(lower, prefix+" ") && !strings.HasPrefix(lower, prefix+":") {
			continue
		}
		remainder := strings.TrimSpace(strings.TrimPrefix(lower, prefix))
		remainder = strings.TrimSpace(strings.TrimPrefix(remainder, ":"))
		suffix, matches := trimRequestedModelReference(remainder, requestedModel)
		return matches && suffix == ""
	}
	return false
}

func trimRequestedModelReference(value, requestedModel string) (string, bool) {
	model := strings.ToLower(strings.TrimSpace(requestedModel))
	if model == "" {
		return "", false
	}
	for _, candidate := range []string{model, "'" + model + "'", `"` + model + `"`, "`" + model + "`"} {
		if value == candidate {
			return "", true
		}
		if !strings.HasPrefix(value, candidate) {
			continue
		}
		remainder := value[len(candidate):]
		if remainder == "" || strings.ContainsRune(" :,", rune(remainder[0])) {
			return strings.TrimLeft(remainder, " :,"), true
		}
	}
	return "", false
}

func isMissingModelPhrase(value string) bool {
	switch strings.Trim(value, " .!;\t\r\n") {
	case "not found", "was not found", "could not be found", "does not exist", "doesn't exist", "not exist", "is unknown", "does not exist or you do not have access to it":
		return true
	default:
		return false
	}
}

// isRequestInvalidError returns true if the error represents a client request
// error that should neither rotate nor penalize credentials. Model-support
// errors remain eligible for alternate routing and keep their model-level state.
func isRequestInvalidError(err error) bool {
	if err == nil {
		return false
	}
	if isStreamTruncatedError(err) {
		// A truncated accepted stream must stop here: the generation was
		// already submitted and must not be replayed on another credential.
		return true
	}
	if isImageGenerationDisabledError(err) {
		return false
	}
	if isRequestScopedError(err) {
		return true
	}
	if isCredentialScopedError(err) {
		return false
	}
	if isCloudflareChallengeError(err) {
		return false
	}
	if isInvalidGrantError(err) {
		return false
	}
	if isCreditBalanceTooLowError(err) {
		return false
	}
	if isModelSupportError(err) {
		return false
	}
	status := statusCodeFromError(err)
	if clienterror.IsRequestFault(status, err) {
		return true
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil && authErr.Message != "" {
		// When authErr.Code is non-empty, Error() formats as "Code: Message" which
		// breaks JSON parsing in clienterror. Re-evaluate against the raw Message body.
		if clienterror.IsRequestFault(status, errors.New(authErr.Message)) {
			return true
		}
	}
	return false
}

func applyAuthFailureState(auth *Auth, resultErr *Error, retryAfter *time.Duration, now time.Time, disableCooling bool) (time.Time, time.Time) {
	return applyAuthFailureWithPolicy(auth, resultErr, retryAfter, now, disableCooling, int(transientErrorCooldownSeconds.Load()))
}
func applyAuthFailureWithPolicy(auth *Auth, resultErr *Error, retryAfter *time.Duration, now time.Time, disableCooling bool, seconds int) (time.Time, time.Time) {
	if auth == nil {
		return time.Time{}, time.Time{}
	}
	seedInitialForceCooldownDeadlines(auth)
	prevAuthRetryAfter := auth.NextRetryAfter
	prevAuthForceUntil := auth.forceCooldownUntil
	prevAuthLastError := auth.LastError
	prevAuthQuota := cooldownFieldsOf(auth.Quota)
	prevAuthQuotaSignals := maps.Clone(auth.Quota.cooldownSignals)
	prevAuthLastErr := cloneError(auth.LastError)
	prevAuthStatusMsg := auth.StatusMessage
	var prevCredQuotaForceUntil time.Time
	if prevAuthQuota.Exceeded && prevAuthQuota.Reason == "credential_quota" && prevAuthQuota.NextRecoverAt.After(now) && auth.credQuotaForceUntil.After(now) {
		prevCredQuotaForceUntil = auth.credQuotaForceUntil
	}
	var ownAuthForceDeadline time.Time
	var ownAuthNonQuotaDeadline time.Time
	isForceAuth := isForceCooldownError(resultErr)
	if !isTOSViolationResultError(resultErr) && shouldSkipCredentialCooldown(resultErr) {
		return time.Time{}, time.Time{}
	}
	defer func() {
		if disableCooling && !isTOSViolationResultError(resultErr) && auth.NextRetryAfter.IsZero() && auth.Quota.NextRecoverAt.IsZero() {
			auth.Unavailable = false
			auth.Quota.Exceeded = false
		}
	}()
	auth.Unavailable = true
	auth.Status = StatusError
	auth.UpdatedAt = now
	if resultErr != nil {
		auth.LastError = cloneError(resultErr)
		if resultErr.Message != "" {
			auth.StatusMessage = resultErr.Message
		}
	}
	statusCode := statusCodeFromResult(resultErr)
	if isTOSViolationResultError(resultErr) {
		// Terminal credential suspension: deactivate so the credential is
		// excluded from selection/rotation, but keep OAuth refresh intact
		// (the suspension is service-scoped per issue #7515; the token and
		// model catalog keep working) so operator tooling can verify
		// account liveness. The appeal detail travels on the result error's
		// Metadata and is persisted onto the credential record below.
		auth.StatusMessage = "tos_violation"
		auth.Status = StatusDisabled
		auth.Disabled = true
		auth.Unavailable = true
		auth.NextRetryAfter = time.Time{}
		auth.LastError = cloneError(resultErr)
		persistTOSViolationMetadata(auth, resultErr)
	} else if isTransientRateLimitResultError(resultErr) && statusCode == http.StatusTooManyRequests {
		// Without a model key the transient capacity rejection degrades to an
		// auth-level transient cooldown (issue 7017), never quota exhaustion.
		next := transientRateLimitRetryAfterWithPolicy(now, retryAfter, disableCooling, seconds)
		ownAuthNonQuotaDeadline = next
		if isForceAuth {
			ownAuthForceDeadline = next
		}
		if !next.IsZero() && auth.Quota.Exceeded && auth.Quota.NextRecoverAt.After(next) {
			next = auth.Quota.NextRecoverAt
		}
		if next.IsZero() && auth.Quota.Exceeded && auth.Quota.NextRecoverAt.After(now) {
			next = auth.Quota.NextRecoverAt
		}
		auth.NextRetryAfter = next
		auth.Unavailable = !next.IsZero()
	} else if isCloudflareChallengeResultError(resultErr) {
		auth.StatusMessage = "cloudflare challenge"
		cfBackoff := 0
		if prevAuthQuota.Reason == "cloudflare challenge" {
			cfBackoff = prevAuthQuota.BackoffLevel
		}
		next, backoffLevel := nextCloudflareCooldown(cfBackoff, disableCooling, now)
		ownAuthNonQuotaDeadline = next
		if prevAuthQuota.Exceeded && prevAuthQuota.Reason == "credential_quota" && prevAuthQuota.NextRecoverAt.After(now) &&
			(!disableCooling || prevCredQuotaForceUntil.After(now)) {
			restored := prevAuthQuota
			if disableCooling && restored.NextRecoverAt.After(prevCredQuotaForceUntil) {
				restored.NextRecoverAt = prevCredQuotaForceUntil
			}
			restored.cooldownSignals = prevAuthQuotaSignals
			applyCooldownFields(&auth.Quota, restored)
			auth.NextRetryAfter = laterTime(next, restored.NextRecoverAt)
		} else {
			applyCooldownFields(&auth.Quota, QuotaState{
				Exceeded:      true,
				Reason:        "cloudflare challenge",
				NextRecoverAt: next,
				BackoffLevel:  backoffLevel,
			})
			auth.NextRetryAfter = next
		}
	} else if isInvalidGrantResultError(resultErr) {
		auth.StatusMessage = "invalid_grant"
		if disableCooling {
			auth.NextRetryAfter = time.Time{}
		} else {
			auth.NextRetryAfter = now.Add(30 * time.Minute)
		}
	} else if isCreditBalanceTooLowResultError(resultErr) {
		auth.StatusMessage = "payment_required"
		if disableCooling {
			auth.NextRetryAfter = time.Time{}
		} else {
			auth.NextRetryAfter = now.Add(30 * time.Minute)
		}
	} else {
		switch statusCode {
		case 401:
			auth.StatusMessage = "unauthorized"
			if disableCooling {
				auth.NextRetryAfter = time.Time{}
			} else {
				auth.NextRetryAfter = now.Add(30 * time.Minute)
			}
		case 402, 403:
			auth.StatusMessage = "payment_required"
			if disableCooling {
				auth.NextRetryAfter = time.Time{}
			} else {
				auth.NextRetryAfter = now.Add(30 * time.Minute)
			}
		case 404:
			auth.StatusMessage = "not_found"
			if disableCooling {
				auth.NextRetryAfter = time.Time{}
			} else if retryAfter != nil && *retryAfter > 0 {
				auth.NextRetryAfter = now.Add(*retryAfter)
			} else {
				auth.NextRetryAfter = now.Add(12 * time.Hour)
			}
		case 429:
			prevQuotaIsChallenge := prevAuthQuota.Reason == "cloudflare challenge"
			if prevQuotaIsChallenge && prevAuthQuota.NextRecoverAt.After(now) {
				if prevAuthQuota.NextRecoverAt.After(auth.nonQuotaCooldownUntil) {
					auth.nonQuotaCooldownUntil = prevAuthQuota.NextRecoverAt
				}
				if prevAuthQuota.NextRecoverAt.After(auth.credentialRetryAfter) {
					auth.credentialRetryAfter = prevAuthQuota.NextRecoverAt
				}
				if prevAuthQuota.NextRecoverAt.After(auth.nonAuthCredentialRetryAfter) {
					auth.nonAuthCredentialRetryAfter = prevAuthQuota.NextRecoverAt
				}
				if auth.nonAuthCredentialLastError == nil && prevAuthLastError != nil && !isQuotaCooldownResultError(prevAuthLastError) {
					auth.nonAuthCredentialLastError = cloneError(prevAuthLastError)
				}
				if auth.nonQuotaCooldownRecordedSeq == 0 && auth.cooldownRecordedSeq > 0 && auth.quotaRecordedSeq == 0 {
					auth.nonQuotaCooldownRecordedSeq = auth.cooldownRecordedSeq
				}
			}
			quotaForFailure := prevAuthQuota
			if prevQuotaIsChallenge {
				quotaForFailure = QuotaState{}
			}
			auth.StatusMessage = "quota exhausted"
			auth.Quota.Exceeded = true
			auth.Quota.Reason = "quota"
			auth.Quota.BackoffLevel = quotaForFailure.BackoffLevel
			var next time.Time
			if !disableCooling {
				if retryAfter != nil {
					cooldown := *retryAfter
					if cooldown < minQuotaCooldownFloor {
						cooldown = minQuotaCooldownFloor
					}
					next = now.Add(cooldown).Round(0)
					if isForceAuth {
						ownAuthForceDeadline = next
					}
				} else {
					reusedOpenAuthWindow := quotaForFailure.NextRecoverAt.After(now)
					baseAuthBackoff := quotaForFailure.BackoffLevel
					next, auth.Quota.BackoffLevel = quotaCooldownAfterFailure(quotaForFailure, now)
					if isForceAuth {
						if !reusedOpenAuthWindow {
							ownAuthForceDeadline = next
						} else if prevAuthForceUntil.After(now) {
							ownAuthForceDeadline = prevAuthForceUntil
						} else {
							ownAuthForceDeadline, _ = quotaCooldownAfterFailure(QuotaState{BackoffLevel: baseAuthBackoff}, now)
						}
					}
				}
				if quotaForFailure.Exceeded && quotaForFailure.NextRecoverAt.After(next) {
					next = quotaForFailure.NextRecoverAt
				}
			}
			auth.Quota.NextRecoverAt = next
			auth.NextRetryAfter = next
		default:
			var transientRetry *time.Duration
			if isTransientCooldownStatus(statusCode) {
				auth.StatusMessage = "transient upstream error"
				transientRetry = retryAfter
			} else if auth.StatusMessage == "" {
				auth.StatusMessage = "request failed"
			}
			auth.NextRetryAfter = transientRetryDeadline(now, transientRetry, disableCooling, seconds)
			auth.Unavailable = !auth.NextRetryAfter.IsZero()
		}
	}
	if isForceAuth && auth.NextRetryAfter.IsZero() {
		auth.NextRetryAfter = now.Add(transientErrorCooldown)
		auth.Unavailable = true
	}
	ownAuthRetryDeadline := auth.NextRetryAfter
	if isForceAuth && ownAuthForceDeadline.After(ownAuthRetryDeadline) {
		ownAuthRetryDeadline = ownAuthForceDeadline
	}
	if !isQuotaCooldownResultError(resultErr) {
		if !ownAuthNonQuotaDeadline.IsZero() || isTransientRateLimitResultError(resultErr) {
			ownAuthRetryDeadline = ownAuthNonQuotaDeadline
		}
		if !isTransientRateLimitResultError(resultErr) && ownAuthNonQuotaDeadline.IsZero() {
			ownAuthNonQuotaDeadline = auth.NextRetryAfter
		}
		if isForceAuth && ownAuthForceDeadline.After(ownAuthNonQuotaDeadline) {
			ownAuthNonQuotaDeadline = ownAuthForceDeadline
		}
		if ownAuthNonQuotaDeadline.After(auth.nonQuotaCooldownUntil) {
			auth.nonQuotaCooldownUntil = ownAuthNonQuotaDeadline
		}
		if executorKeyFromAuth(auth) == "antigravity" && ownAuthNonQuotaDeadline.After(now) {
			if isAntigravityTransientNotFoundResultError(resultErr) {
				if ownAuthNonQuotaDeadline.After(auth.transientNotFoundUntil) {
					auth.transientNotFoundUntil = ownAuthNonQuotaDeadline
				}
			} else if ownAuthNonQuotaDeadline.After(auth.nonTransientNotFoundUntil) {
				auth.nonTransientNotFoundUntil = ownAuthNonQuotaDeadline
				auth.nonTransientNotFoundError = cloneError(resultErr)
			}
		}
	}
	if isForceAuth {
		if ownAuthForceDeadline.IsZero() {
			ownAuthForceDeadline = auth.NextRetryAfter
		}
		if ownAuthForceDeadline.After(prevAuthForceUntil) {
			auth.forceCooldownUntil = ownAuthForceDeadline
		} else {
			auth.forceCooldownUntil = prevAuthForceUntil
		}
	} else {
		auth.forceCooldownUntil = prevAuthForceUntil
	}
	auth.forceCooldownSeeded = true
	if isForceAuth && isQuotaCooldownResultError(resultErr) && ownAuthForceDeadline.After(auth.quotaForceCooldownUntil) {
		auth.quotaForceCooldownUntil = ownAuthForceDeadline
	}
	if prevCredQuotaForceUntil.After(now) {
		if prevCredQuotaForceUntil.After(auth.credQuotaForceUntil) {
			auth.credQuotaForceUntil = prevCredQuotaForceUntil
		}
		if !auth.Quota.Exceeded || auth.Quota.Reason != "credential_quota" || auth.Quota.NextRecoverAt.Before(prevCredQuotaForceUntil) {
			restored := prevAuthQuota
			if disableCooling && restored.NextRecoverAt.After(prevCredQuotaForceUntil) {
				restored.NextRecoverAt = prevCredQuotaForceUntil
			} else if !disableCooling && auth.Quota.Exceeded && auth.Quota.NextRecoverAt.After(restored.NextRecoverAt) {
				restored.NextRecoverAt = auth.Quota.NextRecoverAt
			}
			restored.cooldownSignals = prevAuthQuotaSignals
			applyCooldownFields(&auth.Quota, restored)
		}
	}
	activeAuthForce := auth.forceCooldownUntil
	if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.credQuotaForceUntil.After(activeAuthForce) {
		activeAuthForce = auth.credQuotaForceUntil
	}
	if activeAuthForce.After(now) {
		if auth.NextRetryAfter.Before(activeAuthForce) {
			auth.NextRetryAfter = activeAuthForce
		}
		auth.Unavailable = true
		if (!auth.Quota.Exceeded || auth.Quota.NextRecoverAt.IsZero()) && prevAuthQuota.Exceeded && prevAuthQuota.NextRecoverAt.After(now) {
			restored := prevAuthQuota
			if disableCooling && restored.NextRecoverAt.After(activeAuthForce) {
				restored.NextRecoverAt = activeAuthForce
			}
			restored.cooldownSignals = prevAuthQuotaSignals
			applyCooldownFields(&auth.Quota, restored)
		}
	}
	// A later failure only extends a still-live credential cooldown; a
	// deliberate zero write (disableCooling) still clears it.
	if !auth.NextRetryAfter.IsZero() && prevAuthRetryAfter.After(auth.NextRetryAfter) && prevAuthRetryAfter.After(now) {
		auth.NextRetryAfter = prevAuthRetryAfter
		if executorKeyFromAuth(auth) == "antigravity" && isAntigravityTransientNotFoundResultError(resultErr) && prevAuthLastErr != nil && !isAntigravityTransientNotFoundResultError(prevAuthLastErr) {
			auth.LastError = cloneError(prevAuthLastErr)
			auth.StatusMessage = prevAuthStatusMsg
		}
	}
	if !isForceAuth {
		return time.Time{}, ownAuthRetryDeadline
	}
	return ownAuthForceDeadline, ownAuthRetryDeadline
}

// quotaCooldownAfterFailure returns the recovery deadline and backoff level for
// a quota failure observed at now. Failures that land while a previous quota
// window is still open reuse that window instead of escalating, so a burst of
// concurrent in-flight failures advances the backoff ladder at most once per
// window.
func quotaCooldownAfterFailure(quota QuotaState, now time.Time) (time.Time, int) {
	if quota.NextRecoverAt.After(now) {
		return quota.NextRecoverAt, quota.BackoffLevel
	}
	cooldown, nextLevel := nextQuotaCooldown(quota.BackoffLevel, false)
	var next time.Time
	if cooldown > 0 {
		next = now.Add(cooldown).Round(0)
	}
	return next, nextLevel
}

// nextQuotaCooldown returns the next cooldown duration and updated backoff level for repeated quota errors.
func nextQuotaCooldown(prevLevel int, disableCooling bool) (time.Duration, int) {
	if prevLevel < 0 {
		prevLevel = 0
	}
	if disableCooling {
		return 0, prevLevel
	}
	cooldown := quotaBackoffBase * time.Duration(1<<prevLevel)
	if cooldown < quotaBackoffBase {
		cooldown = quotaBackoffBase
	}
	if cooldown >= quotaBackoffMax {
		return quotaBackoffMax, prevLevel
	}
	return cooldown, prevLevel + 1
}

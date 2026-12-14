package auth

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// EarliestResetSelector spends the earliest known quota reset first, preferring
// weekly windows when available, across native and plugin quota providers.
// Explicit priority tiers, transport preferences and session affinity still apply.
// Equal known resets use round-robin; when no reset is known, all eligible
// credentials rotate. A known reset takes precedence over an unknown reset.
// Passive-only providers learn deadlines from traffic, without forced discovery.
type EarliestResetSelector struct {
	roundRobin RoundRobinSelector
}

// Keep observations across two failed probes without expiring them between polls.
const routingQuotaMaxAge = 3 * routingQuotaRefreshInterval

func usesEarliestReset(selector Selector) bool {
	if affinity, ok := selector.(*SessionAffinitySelector); ok && affinity != nil {
		selector = affinity.fallback
	}
	_, ok := selector.(*EarliestResetSelector)
	return ok
}

func (s *EarliestResetSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	ctx = WithCodexClientRequest(ctx, IsCodexClientRequest(ctx, opts.Headers))
	ctx = withRoutingQuotaSelectionViews(ctx)
	if isAntigravityPromptCacheKeepalive(provider, auths, opts) {
		return nil, unboundKeepaliveError()
	}
	now := time.Now()
	quotaModel := routingRequestedModel(ctx, model)
	available, err := getSelectorAvailableAuths(ctx, routingQuotaAvailabilityAuths(ctx, auths, now, quotaModel), provider, model, now)
	if err != nil {
		return nil, err
	}
	available = preferCodexWebsocketAuths(ctx, provider, available)
	var earliest routingResetChoice
	for _, candidate := range available {
		if reset := routingResetForSelection(ctx, candidate, now, routingSelectionModel(ctx, candidate, quotaModel)); reset.betterThan(earliest) {
			earliest = reset
		}
	}
	if !earliest.at.IsZero() {
		matched := make([]*Auth, 0, len(available))
		for _, candidate := range available {
			if routingResetForSelection(ctx, candidate, now, routingSelectionModel(ctx, candidate, quotaModel)).equal(earliest) {
				matched = append(matched, candidate)
			}
		}
		available = matched
	}
	return s.roundRobin.Pick(ctx, provider, model, opts, available)
}

func quotaSignal(auth *Auth, key string) string {
	return auth.Quota.Signals[http.CanonicalHeaderKey(key)]
}

func codexWindowReset(auth *Auth, prefix string) time.Time {
	if reset, ok := util.ParseQuotaResetTimestamp(quotaSignal(auth, prefix+"Reset-At")); ok {
		return reset
	}
	if seconds, err := strconv.ParseInt(quotaSignal(auth, prefix+"Reset-After-Seconds"), 10, 64); err == nil && seconds >= 0 && seconds <= 31*24*60*60 {
		return routingQuotaComponentAt(auth.Quota, prefix).Add(time.Duration(seconds) * time.Second)
	}
	return time.Time{}
}

// routingQuotaExhausted is strategy-local and never writes cooldown state.
func routingQuotaExhausted(auth *Auth, now time.Time, model ...string) bool {
	return routingSnapshotExhausted(routingSnapshotForAuth(auth, now, model...), now, model...)
}

func routingSnapshotExhausted(snapshot *RoutingQuotaSnapshot, now time.Time, model ...string) bool {
	if snapshot == nil {
		return false
	}
	windows := routingBlockingWindows(snapshot, model...)
	if len(windows) == 0 {
		return snapshot.Denied
	}
	for _, w := range windows {
		if w.ResetAt.IsZero() || w.ResetAt.After(now) {
			return true
		}
	}
	return false
}

// Devin refresh observations describe the metered pool, not every model. Under
// model-level cooling, actual model cooldowns remain authoritative; normalized
// sources may still explicitly supply scoped windows.
func routingQuotaExhaustedForRequest(ctx context.Context, auth *Auth, now time.Time, model string) bool {
	return routingSnapshotExhausted(routingSnapshotForRequest(ctx, auth, now, model), now, model)
}

func routingSnapshotForRequest(ctx context.Context, auth *Auth, now time.Time, model string) *RoutingQuotaSnapshot {
	if auth != nil && strings.EqualFold(auth.Provider, "devin") && ctx != nil && ctx.Value(routingQuotaDevinModelCoolingKey{}) == true {
		return verifiedNormalizedRoutingSnapshot(auth.Quota.Routing, now, model)
	}
	return routingSnapshotForSelection(ctx, auth, now, model)
}

func filterRoutingQuotaAuths(ctx context.Context, auths []*Auth, now time.Time, model string) []*Auth {
	filtered := make([]*Auth, 0, len(auths))
	for _, candidate := range auths {
		if !routingQuotaExhaustedForRequest(ctx, candidate, now, routingSelectionModel(ctx, candidate, model)) {
			filtered = append(filtered, candidate)
		}
	}
	return filtered
}

func routingQuotaPredicate(predicate func(*scheduledAuth) bool, strategy schedulerStrategy, now time.Time, model string, ctx context.Context) func(*scheduledAuth) bool {
	if strategy != schedulerStrategyEarliestReset {
		return predicate
	}
	return func(entry *scheduledAuth) bool {
		return predicate(entry) && !routingQuotaExhaustedForRequest(ctx, entry.auth, now, routingSelectionModel(ctx, entry.auth, model))
	}
}

func (v *readyView) pickEarliestReset(predicate func(*scheduledAuth) bool, now time.Time, model string, contexts ...context.Context) *scheduledAuth {
	var ctx context.Context
	if len(contexts) > 0 {
		ctx = contexts[0]
	}
	model = routingRequestedModel(ctx, model)
	var earliest routingResetChoice
	for _, entry := range v.flat {
		if !predicate(entry) {
			continue
		}
		if reset := routingResetForSelection(ctx, entry.auth, now, routingSelectionModel(ctx, entry.auth, model)); reset.betterThan(earliest) {
			earliest = reset
		}
	}
	if earliest.at.IsZero() {
		return v.pickRoundRobin(predicate)
	}
	return v.pickRoundRobin(func(entry *scheduledAuth) bool {
		return predicate(entry) && routingResetForSelection(ctx, entry.auth, now, routingSelectionModel(ctx, entry.auth, model)).equal(earliest)
	})
}

// routingQuotaModelKey retains the original route across canonical scheduler
// shards and selectors receiving an already-resolved availability model.
type routingQuotaModelKey struct{}

func routingRequestedModel(ctx context.Context, fallback string) string {
	if ctx != nil {
		if route, ok := ctx.Value(routingQuotaModelKey{}).(string); ok {
			return route
		}
	}
	return fallback
}

func withRoutingRequestedModel(ctx context.Context, model string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, routingQuotaModelKey{}, model)
}

// A root usage probe does not identify which model uses the main quota pool.
const routingQuotaUnmappedPool = "__unmapped_quota_pool__"

type routingQuotaResolverKey struct{}
type routingQuotaCooldownResolverKey struct{}
type routingQuotaDevinModelCoolingKey struct{}
type routingQuotaModelResolver func(*Auth, string) string

func (m *Manager) withRoutingQuotaResolver(ctx context.Context) context.Context {
	if m == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Value(routingQuotaResolverKey{}) != nil {
		return ctx
	}
	ctx = context.WithValue(ctx, routingQuotaDevinModelCoolingKey{}, m.devinModelLevelCoolingEnabled())
	ctx = context.WithValue(ctx, routingQuotaCooldownResolverKey{}, routingQuotaModelResolver(m.selectionModelForAuth))
	return context.WithValue(ctx, routingQuotaResolverKey{}, routingQuotaModelResolver(m.routingQuotaModelForAuth))
}

func routingSelectionModel(ctx context.Context, auth *Auth, route string) string {
	if ctx != nil {
		if resolve, ok := ctx.Value(routingQuotaResolverKey{}).(routingQuotaModelResolver); ok {
			return resolve(auth, route)
		}
	}
	return route
}

func routingQuotaAuthForModel(auth *Auth, models ...string) *Auth {
	if auth == nil {
		return nil
	}
	codex := strings.EqualFold(auth.Provider, "codex")
	model := ""
	if len(models) > 0 {
		model = canonicalModelKey(models[0])
	}
	claude := strings.EqualFold(auth.Provider, "claude")
	if model == "" && !claude && !codex {
		if auth.Quota.observationModel == "" {
			if strings.EqualFold(auth.Provider, "devin") {
				copyAuth := *auth
				copyAuth.Quota = nativeRoutingQuotaAfterVerify(auth, auth.Quota, model, true)
				return &copyAuth
			}
			return auth
		}
		return nil
	}
	if codex {
		return codexRoutingQuotaAuthForModel(auth, model)
	}
	if claude {
		return claudeRoutingQuotaAuthForModel(auth, model)
	}
	var selected *Auth
	consider := func(quota QuotaState, root bool) {
		quota = nativeRoutingQuotaAfterVerify(auth, quota, model, root)
		applicable := sameCanonicalModelKey(quota.observationModel, model) || root && quota.observationModel == ""
		if applicable && (selected == nil || quota.ObservedAt.After(selected.Quota.ObservedAt)) {
			candidate := *auth
			candidate.Quota = quota
			selected = &candidate
		}
	}
	consider(auth.Quota, true)
	for _, state := range auth.ModelStates {
		if state != nil {
			consider(state.Quota, false)
		}
	}
	for _, scope := range auth.Quota.routingScopes {
		consider(scope, scope.observationModel == "")
	}

	return selected
}

// Snapshot deadlines are request-local availability data, never persisted cooldowns.
func routingQuotaRetryAt(ctx context.Context, a *Auth, now time.Time, model string, cooldownModels ...string) time.Time {
	cooldownModel := model
	if len(cooldownModels) > 0 {
		cooldownModel = cooldownModels[0]
	}
	if a == nil || a.Disabled || a.Status == StatusDisabled || hasUnauthorizedAuthFailure(a) {
		return time.Time{}
	}
	blocked, _, blockedUntil := isAuthBlockedForModelForRequest(ctx, a, cooldownModel, now)
	if blocked && blockedUntil.IsZero() {
		return time.Time{}
	}
	if !routingQuotaExhaustedForRequest(ctx, a, now, model) {
		return time.Time{}
	}
	snapshot := routingSnapshotForRequest(ctx, a, now, model)
	var next time.Time
	windows := routingBlockingWindows(snapshot, model)
	explicit := false
	for _, w := range windows {
		explicit = explicit || w.RemainingFraction != nil && *w.RemainingFraction == 0 && !w.observedAt.Before(w.windowStartedAt)
	}
	for _, w := range windows {
		if !w.ResetAt.IsZero() && !w.ResetAt.After(now) {
			continue
		}
		at := w.observedAt
		if at.IsZero() {
			at = snapshot.ObservedAt
		}
		release := at.Add(routingQuotaMaxAge)
		if !w.ResetAt.IsZero() && w.ResetAt.Before(release) {
			release = w.ResetAt
		}
		if !w.deniedAt.IsZero() && !(w.RemainingFraction != nil && *w.RemainingFraction == 0) {
			if expiry := w.deniedAt.Add(routingQuotaMaxAge); expiry.Before(release) {
				release = expiry
			}
		}
		if snapshot.Denied && !explicit {
			at := snapshot.deniedAt
			if at.IsZero() {
				at = snapshot.ObservedAt
			}
			if expiry := at.Add(routingQuotaMaxAge); expiry.Before(release) {
				release = expiry
			}
		}
		if release.After(next) {
			next = release
		}
	}
	if len(windows) == 0 && snapshot.Denied {
		at := snapshot.deniedAt
		if at.IsZero() {
			at = snapshot.ObservedAt
		}
		next = at.Add(routingQuotaMaxAge)
	}
	if blockedUntil.After(next) {
		next = blockedUntil
	}
	return next
}

func routingQuotaAvailabilityAuths(ctx context.Context, auths []*Auth, now time.Time, route string, clientHeaders ...http.Header) []*Auth {
	ctx = WithCodexClientRequest(ctx, IsCodexClientRequest(ctx, clientHeaders...))
	out := make([]*Auth, 0, len(auths))
	for _, a := range auths {
		model := routingSelectionModel(ctx, a, route)
		if !routingQuotaExhaustedForRequest(ctx, a, now, model) {
			out = append(out, a)
			continue
		}
		cooldownModel := routingCooldownModel(ctx, a, route)
		next := routingQuotaRetryAt(ctx, a, now, model, cooldownModel)
		if next.IsZero() {
			if blocked, _, _ := isAuthBlockedForModelForRequest(ctx, a, cooldownModel, now); blocked {
				out = append(out, a)
			}
			continue
		}
		copyAuth := a.Clone()
		copyAuth.Quota.Exceeded = true
		copyAuth.Quota.Reason = "credential_quota"
		copyAuth.Quota.NextRecoverAt = next
		out = append(out, copyAuth)
	}
	return out
}

func routingQuotaErrorContext(ctx context.Context, strategy schedulerStrategy) context.Context {
	if strategy != schedulerStrategyEarliestReset {
		return nil
	}
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// Empty observations invalidate pre-reset exhaustion and retain a freshness
// watermark so a probe started before the reset cannot publish stale results.
func invalidateResetQuotaObservation(quota *QuotaState, now time.Time) {
	quota.ClearObservationSignals()
	quota.routingPools = nil
	quota.routingScopes = nil
	quota.routingResetAt = now
	quota.routingVerifiedAt = nil
	quota.ObservedAt = now
	quota.Routing = &RoutingQuotaSnapshot{ObservedAt: now}
}

// IsAuthAvailableForModel includes the configured strategy's transient quota
// observations, for long-lived transports that preflight an existing pin.
func (m *Manager) IsAuthAvailableForModel(auth *Auth, model string, now time.Time) bool {
	if auth == nil {
		return false
	}
	if m == nil {
		return IsAuthAvailableForModel(auth, model, now)
	}
	route := model
	model = m.selectionModelForAuth(auth, route)
	if !IsAuthAvailableForModel(auth, model, now) {
		return false
	}
	if m.HomeEnabled() || !usesEarliestReset(m.Selector()) {
		return true
	}
	ctx := m.withRoutingQuotaResolver(context.Background())
	return !routingQuotaExhaustedForRequest(ctx, auth, now, m.routingQuotaModelForAuth(auth, route))
}

// Availability and retry hints must use exactly the same blocking windows.
// A blanket denial refers only to windows already observed when it arrived.
// Later independent windows must not extend its advertised recovery deadline.
func routingDenialBasisWindows(snapshot *RoutingQuotaSnapshot, models ...string) []RoutingQuotaWindow {
	at := snapshot.deniedAt
	if at.IsZero() {
		at = snapshot.ObservedAt
	}
	var basis []RoutingQuotaWindow
	for _, w := range snapshot.Windows {
		observed := routingWindowUsageAt(w, snapshot.ObservedAt)
		if !observed.IsZero() && !observed.After(at) && at.Sub(observed) < routingQuotaMaxAge &&
			(w.ResetAt.IsZero() || w.ResetAt.After(at)) {
			basis = append(basis, w)
		}
	}
	return applicableRoutingWindows(&RoutingQuotaSnapshot{Windows: basis}, models...)
}

func routingBlockingWindows(snapshot *RoutingQuotaSnapshot, models ...string) []RoutingQuotaWindow {
	if snapshot == nil {
		return nil
	}
	explicit := func(w RoutingQuotaWindow) bool {
		return !w.deniedAt.IsZero() || !w.explicitlyAllowed && w.RemainingFraction != nil && *w.RemainingFraction == 0 && !w.observedAt.Before(w.windowStartedAt)
	}
	windows := applicableRoutingWindows(snapshot, models...)
	blocked := make([]RoutingQuotaWindow, 0, len(windows))
	appendUnique := func(w RoutingQuotaWindow) {
		for _, existing := range blocked {
			if existing.Name == w.Name && existing.PeriodSeconds == w.PeriodSeconds && existing.ResetAt.Equal(w.ResetAt) &&
				existing.RemainingFraction == w.RemainingFraction && existing.observedAt.Equal(w.observedAt) && existing.deniedAt.Equal(w.deniedAt) {
				return
			}
		}
		blocked = append(blocked, w)
	}
	for _, w := range windows {
		if explicit(w) {
			appendUnique(w)
		}
	}
	if !snapshot.Denied {
		return blocked
	}
	// Later exhaustion is independent of the original blanket denial. Only
	// explicit exhaustion in its original basis can explain that denial.
	windows = routingDenialBasisWindows(snapshot, models...)
	originalExplicit, unknown := false, false
	for _, w := range windows {
		originalExplicit = originalExplicit || explicit(w)
		unknown = unknown || w.RemainingFraction == nil
	}
	for _, w := range windows {
		if originalExplicit && explicit(w) || !originalExplicit && (!unknown || w.RemainingFraction == nil) {
			appendUnique(w)
		}
	}
	return blocked
}

func codexRoutingObservationHasPool(auth *Auth, model string) bool {
	prefix := codexRoutingQuotaPrefix(auth, model)
	if prefix == "" {
		return false
	}
	for key := range auth.Quota.Signals {
		k := strings.ToLower(key)
		p := strings.ToLower(prefix)
		if k == p+"allowed" || k == p+"limit-reached" || strings.HasPrefix(k, p+"primary-") || strings.HasPrefix(k, p+"secondary-") {
			return true
		}
	}
	return false
}

func (m *Manager) routingQuotaModelForAuth(auth *Auth, route string) string {
	return m.routingQuotaModelForResolvedAuth(auth, m.selectionModelForAuth(auth, route))
}

// Result model keys have already passed OAuth/published-route resolution. Only
// API-key execution aliases still need applying before matching quota pools.
func (m *Manager) routingQuotaModelForResolvedAuth(auth *Auth, model string) string {
	if m.usesPublishedModelRoutes(auth) {
		return model
	}
	return m.applyAPIKeyModelAlias(auth, model)
}

// Prefer the upstream captured at dispatch. Direct MarkResult callers without
// a dispatch context retain the legacy exact-route resolution fallback.
func (m *Manager) routingQuotaModelForResult(ctx context.Context, auth *Auth, model string, result Result) string {
	if dispatched, ok := ctx.Value(routingQuotaDispatchKey{}).(routingQuotaDispatch); ok && auth != nil && dispatched.authID == auth.ID {
		return dispatched.model
	}
	if auth.AuthKind() == AuthKindAPIKey && !m.usesPublishedModelRoutes(auth) {
		route := strings.TrimSpace(result.RouteModel)
		if route == "" {
			route = strings.TrimSpace(result.Model)
		}
		if route != "" {
			return m.routingQuotaModelForAuth(auth, route)
		}
	}
	return m.routingQuotaModelForResolvedAuth(auth, model)
}

func routingCooldownModel(ctx context.Context, auth *Auth, route string) string {
	if ctx != nil {
		if resolve, ok := ctx.Value(routingQuotaCooldownResolverKey{}).(routingQuotaModelResolver); ok {
			return resolve(auth, route)
		}
	}
	return route
}

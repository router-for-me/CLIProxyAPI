package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	baseauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// RefreshEvaluator allows runtime state to override refresh decisions.
type RefreshEvaluator interface {
	ShouldRefresh(now time.Time, auth *Auth) bool
}

type deferredRefreshLogEntry struct {
	reason            string
	expired           bool
	registrationEpoch uint64
	credentialVersion uint64
}

func normalizeDeferredRefreshLogReason(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	const suffix = " remaining)"
	if end := strings.Index(msg, suffix); end >= 0 {
		if start := strings.LastIndex(msg[:end], " ("); start >= 0 {
			msg = msg[:start] + msg[end+len(suffix):]
		}
	}
	return msg
}

func (m *Manager) clearDeferredRefreshLog(id string) {
	if m == nil || id == "" {
		return
	}
	m.mu.Lock()
	if m.deferredRefreshLog != nil {
		delete(m.deferredRefreshLog, id)
	}
	m.mu.Unlock()
}

const (
	refreshCheckInterval    = 5 * time.Second
	refreshMaxConcurrency   = 16
	refreshPendingBackoff   = time.Minute
	refreshFailureBackoff   = 5 * time.Minute
	invalidGrantBackoffBase = time.Minute
	invalidGrantBackoffMax  = 30 * time.Minute
	// refreshIneffectiveBackoff throttles refresh attempts when an executor returns
	// success but the auth still evaluates as needing refresh (e.g. token expiry
	// wasn't updated). Without this guard, the auto-refresh loop can tight-loop and
	// burn CPU at idle.
	refreshIneffectiveBackoff = 30 * time.Second
	quotaBackoffBase          = time.Second
	quotaBackoffMax           = 30 * time.Minute
	minQuotaCooldownFloor     = 10 * time.Second
	transientErrorCooldown    = time.Minute
)

// StartAutoRefresh launches a background loop that evaluates auth freshness
// every few seconds and triggers refresh operations when required.
// Only one loop is kept alive; starting a new one cancels the previous run.
func (m *Manager) StartAutoRefresh(parent context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = refreshCheckInterval
	}

	m.mu.Lock()
	cancelPrev := m.refreshCancel
	m.refreshCancel = nil
	m.refreshLoop = nil
	m.mu.Unlock()
	if cancelPrev != nil {
		cancelPrev()
	}

	ctx, cancelCtx := context.WithCancel(parent)
	workers := m.refreshWorkers()
	loop := newAuthAutoRefreshLoop(m, interval, workers)

	m.mu.Lock()
	m.refreshCancel = cancelCtx
	m.refreshLoop = loop
	m.mu.Unlock()

	loop.rebuild(time.Now())
	go loop.run(ctx)
}

// StopAutoRefresh cancels the background refresh loop, if running.
// It also stops the selector if it implements StoppableSelector.
func (m *Manager) StopAutoRefresh() {
	if m == nil {
		return
	}
	m.mu.Lock()
	cancel := m.refreshCancel
	m.refreshCancel = nil
	m.refreshLoop = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// Stop selector if it implements StoppableSelector (e.g., SessionAffinitySelector)
	sel := m.Selector()
	if stoppable, ok := sel.(StoppableSelector); ok && stoppable != nil {
		stoppable.Stop()
	}
}

// StopAutoRefreshContext cancels the background refresh loop and waits, within ctx,
// for in-flight auto-refresh workers to finish persisting refreshed credentials.
func (m *Manager) StopAutoRefreshContext(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.StopAutoRefresh()

	m.mu.Lock()
	if m.autoRefreshInFlight == 0 {
		m.mu.Unlock()
		return nil
	}
	idleCh := m.autoRefreshIdleCh
	m.mu.Unlock()

	select {
	case <-idleCh:
		return nil
	default:
	}

	select {
	case <-idleCh:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("stop auth auto-refresh: %w", ctx.Err())
	}
}

func (m *Manager) queueRefreshReschedule(authID string) {
	if m == nil || authID == "" {
		return
	}
	m.mu.RLock()
	loop := m.refreshLoop
	m.mu.RUnlock()
	if loop == nil {
		return
	}
	loop.queueReschedule(authID)
}

func (m *Manager) queueRefreshUnschedule(authID string) {
	if m == nil || authID == "" {
		return
	}
	m.mu.RLock()
	loop := m.refreshLoop
	m.mu.RUnlock()
	if loop == nil {
		return
	}
	loop.remove(authID)
}

// SetPluginAuthRefresher also rechecks credentials skipped before a plugin reload.
func (m *Manager) SetPluginAuthRefresher(refresher PluginAuthRefresher) {
	if m == nil {
		return
	}
	m.pluginRefresherMu.Lock()
	m.pluginRefresher = refresher
	m.pluginRefresherMu.Unlock()

	m.mu.RLock()
	defer m.mu.RUnlock()
	if loop := m.refreshLoop; loop != nil {
		for id, a := range m.auths {
			if strings.EqualFold(authAttribute(a, AttributePluginOwned), "true") {
				loop.queueReschedule(id)
			}
		}
	}
}

// Only the missing-grant exception changes the execution route. Native grants,
// runtime evaluators and Home continue through the registered executor.
func (m *Manager) refreshRoute(a *Auth, now time.Time) (plugin PluginAuthRefresher, supported bool) {
	if authDisallowsRefresh(a) {
		return nil, false
	}
	caps := m.refreshCapabilities(a)
	// Native Codex executors may recover a grant from disk on explicit refresh.
	pluginCodex := strings.EqualFold(authAttribute(a, AttributePluginOwned), "true") && caps.codexRefreshUnavailable(a, now)
	if !pluginCodex && !caps.claudeRefreshUnavailable(a) {
		return nil, true
	}
	plugin, _ = caps.PluginRenewal.(PluginAuthRefresher)
	if plugin == nil || !plugin.CanRefreshAuth(a) {
		return nil, false
	}
	return plugin, true
}

func (m *Manager) shouldRefresh(a *Auth, now time.Time) bool {
	check := m.antigravityRefreshPolicy(a).CredentialCheck(a, now, refreshCheckInterval, true, m.refreshCapabilities(a))
	if check.EvaluateRuntime {
		return a.Runtime.(RefreshEvaluator).ShouldRefresh(now, a)
	}
	return !check.Next.IsZero() && !check.Next.After(now)
}

// Workers check the mode again after queueing and after obtaining a refresh lease.
func (m *Manager) skipLazyBackgroundRefresh(a *Auth) bool {
	return a != nil && !m.antigravityRefreshPolicy(a).Background(a.Provider) && !refreshRetryBlocked(a)
}

func authPreferredInterval(a *Auth) time.Duration {
	if a == nil {
		return 0
	}
	if d := durationFromMetadata(a.Metadata, "refresh_interval_seconds", "refreshIntervalSeconds", "refresh_interval", "refreshInterval"); d > 0 {
		return d
	}
	if d := durationFromAttributes(a.Attributes, "refresh_interval_seconds", "refreshIntervalSeconds", "refresh_interval", "refreshInterval"); d > 0 {
		return d
	}
	return 0
}

func durationFromMetadata(meta map[string]any, keys ...string) time.Duration {
	if len(meta) == 0 {
		return 0
	}
	for _, key := range keys {
		if val, ok := meta[key]; ok {
			if dur := parseDurationValue(val); dur > 0 {
				return dur
			}
		}
	}
	return 0
}

func durationFromAttributes(attrs map[string]string, keys ...string) time.Duration {
	if len(attrs) == 0 {
		return 0
	}
	for _, key := range keys {
		if val, ok := attrs[key]; ok {
			if dur := parseDurationString(val); dur > 0 {
				return dur
			}
		}
	}
	return 0
}

func parseDurationValue(val any) time.Duration {
	switch v := val.(type) {
	case time.Duration:
		if v <= 0 {
			return 0
		}
		return v
	case int:
		if v <= 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case int32:
		if v <= 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case int64:
		if v <= 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case uint:
		if v == 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case uint32:
		if v == 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case uint64:
		if v == 0 {
			return 0
		}
		return time.Duration(v) * time.Second
	case float32:
		if v <= 0 {
			return 0
		}
		return time.Duration(float64(v) * float64(time.Second))
	case float64:
		if v <= 0 {
			return 0
		}
		return time.Duration(v * float64(time.Second))
	case json.Number:
		if i, err := v.Int64(); err == nil {
			if i <= 0 {
				return 0
			}
			return time.Duration(i) * time.Second
		}
		if f, err := v.Float64(); err == nil && f > 0 {
			return time.Duration(f * float64(time.Second))
		}
	case string:
		return parseDurationString(v)
	}
	return 0
}

func parseDurationString(raw string) time.Duration {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if dur, err := time.ParseDuration(s); err == nil && dur > 0 {
		return dur
	}
	if secs, err := strconv.ParseFloat(s, 64); err == nil && secs > 0 {
		return time.Duration(secs * float64(time.Second))
	}
	return 0
}

func authLastRefreshTimestamp(a *Auth) (time.Time, bool) {
	if a == nil {
		return time.Time{}, false
	}
	if ts, ok := LastRefreshTimestampFromMetadata(a.Metadata); ok {
		return ts, true
	}
	if a.Attributes != nil {
		for _, key := range lastRefreshMetadataKeys {
			if val := strings.TrimSpace(a.Attributes[key]); val != "" {
				if ts, ok := parseTimeValue(val); ok && isValidRefreshTimestamp(ts) {
					return ts.UTC(), true
				}
			}
		}
	}
	return time.Time{}, false
}

func refreshedLastRefreshedAt(base, updated *Auth, now time.Time) time.Time {
	if updated != nil && updated.CodexRefreshPatch != nil && !updated.CodexRefreshPatch.UpstreamRefreshed() {
		return ReconcileLastRefreshedAt(base, updated, updated.CodexRefreshPatch.RefreshedOuter())
	}
	return now
}

func lookupMetadataTime(meta map[string]any, keys ...string) (time.Time, bool) {
	for _, key := range keys {
		if val, ok := meta[key]; ok {
			if ts, ok1 := parseTimeValue(val); ok1 {
				return ts, true
			}
		}
	}
	return time.Time{}, false
}

func (m *Manager) markRefreshPending(loop *authAutoRefreshLoop, id string, registrationEpoch uint64, now time.Time) *authRefreshJob {
	m.mu.Lock()
	auth := m.auths[id]
	if auth == nil || auth.RegistrationEpoch != registrationEpoch || hasUnauthorizedAuthFailure(auth) || hasDisabledInvalidGrantFailure(auth) || hasClaudeAccountOnHoldDisabled(auth) || m.shouldSkipAntigravityTOSRefresh(auth) || m.skipLazyBackgroundRefresh(auth) {
		m.mu.Unlock()
		return nil
	}
	if m.refreshJobs[id] != nil || (!auth.NextRefreshAfter.IsZero() && now.Before(auth.NextRefreshAfter)) {
		m.mu.Unlock()
		return nil
	}
	job := &authRefreshJob{
		id:                id,
		registrationEpoch: registrationEpoch,
		pendingUntil:      now.Add(refreshPendingBackoff),
		loop:              loop,
	}
	if m.refreshJobs == nil {
		m.refreshJobs = make(map[string]*authRefreshJob)
	}
	m.refreshJobs[id] = job
	auth.NextRefreshAfter = job.pendingUntil
	auth.Generation++
	auth.UpdatedAt = now
	m.mu.Unlock()

	m.queueRefreshReschedule(id)
	return job
}

type autoRefreshPersistDoneKey struct{}

func withAutoRefreshPersistDone(ctx context.Context, fn func()) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, autoRefreshPersistDoneKey{}, fn)
}

func detachAutoRefreshPersistDone(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		return context.Background(), nil
	}
	fn, _ := ctx.Value(autoRefreshPersistDoneKey{}).(func())
	if fn == nil {
		return ctx, nil
	}
	return context.WithValue(ctx, autoRefreshPersistDoneKey{}, (func())(nil)), fn
}

type backgroundRefreshContextKey struct{}

func withBackgroundRefresh(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, backgroundRefreshContextKey{}, true)
}

func isBackgroundRefreshContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(backgroundRefreshContextKey{}).(bool)
	return v
}

func (m *Manager) beginRefreshJob(ctx context.Context, job *authRefreshJob) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	auth := m.auths[job.id]
	if ctx.Err() != nil || m.refreshJobs[job.id] != job || auth == nil || auth.RegistrationEpoch != job.registrationEpoch {
		return false
	}
	if m.shouldSkipAntigravityTOSRefresh(auth) {
		return false
	}
	job.running = true
	return true
}

func (m *Manager) beginAutoRefreshJob(ctx context.Context, job *authRefreshJob) (func(), bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	auth := m.auths[job.id]
	if ctx.Err() != nil || m.refreshJobs[job.id] != job || auth == nil || auth.RegistrationEpoch != job.registrationEpoch {
		return nil, false
	}
	if m.shouldSkipAntigravityTOSRefresh(auth) || m.skipLazyBackgroundRefresh(auth) {
		return nil, false
	}
	job.running = true
	m.autoRefreshInFlight++
	if m.autoRefreshIdleCh == nil {
		m.autoRefreshIdleCh = make(chan struct{})
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			m.finishAutoRefreshInFlight()
		})
	}
	return release, true
}

func (m *Manager) finishAutoRefreshInFlight() {
	m.mu.Lock()
	if m.autoRefreshInFlight > 0 {
		m.autoRefreshInFlight--
	}
	if m.autoRefreshInFlight == 0 && m.autoRefreshIdleCh != nil {
		close(m.autoRefreshIdleCh)
		m.autoRefreshIdleCh = nil
	}
	m.mu.Unlock()
}

func (m *Manager) finishRefreshJob(job *authRefreshJob, retryAt time.Time, queuedOnly bool) {
	m.mu.Lock()
	if m.refreshJobs[job.id] != job || (queuedOnly && job.running) {
		m.mu.Unlock()
		return
	}
	delete(m.refreshJobs, job.id)
	if auth := m.auths[job.id]; auth != nil && auth.RegistrationEpoch == job.registrationEpoch && auth.NextRefreshAfter.Equal(job.pendingUntil) {
		// Clear only this job's pending marker, preserving newer refresh outcomes.
		auth.NextRefreshAfter = retryAt
		auth.Generation++
		auth.UpdatedAt = time.Now()
	}
	m.mu.Unlock()
	// Notify the current loop, which may differ from the job's original loop.
	m.queueRefreshReschedule(job.id)
}

type authRefreshLock struct {
	gate    chan struct{}
	waiters atomic.Int32
}

// lockRefreshContext acquires the per-credential refresh lock while honoring ctx cancellation
// whenever lock acquisition would block behind another holder.
func (m *Manager) lockRefreshContext(ctx context.Context, id string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	lockValue, _ := m.refreshLocks.LoadOrStore(id, &authRefreshLock{gate: make(chan struct{}, 1)})
	lock, ok := lockValue.(*authRefreshLock)
	if !ok || lock == nil || lock.gate == nil {
		lock = &authRefreshLock{gate: make(chan struct{}, 1)}
		m.refreshLocks.Store(id, lock)
	}
	select {
	case lock.gate <- struct{}{}:
	default:
		lock.waiters.Add(1)
		select {
		case lock.gate <- struct{}{}:
			lock.waiters.Add(-1)
			if errCtx := ctx.Err(); errCtx != nil {
				<-lock.gate
				return nil, errCtx
			}
		case <-ctx.Done():
			lock.waiters.Add(-1)
			return nil, ctx.Err()
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			<-lock.gate
		})
	}, nil
}

func authOuterAccessToken(auth *Auth) string {
	if token := authMetadataString(auth, "access_token"); token != "" {
		return token
	}
	return authMetadataString(auth, "accessToken")
}

func authAccessToken(auth *Auth) string {
	if IsCodexUseSIWC(auth) {
		return authSIWCTokenField(auth, "access_token")
	}
	return authOuterAccessToken(auth)
}

func authAccessTokenForRequest(ctx context.Context, auth *Auth, clientHeaders ...http.Header) string {
	if IsCodexUseSIWCForRequest(ctx, auth, clientHeaders...) {
		return authSIWCTokenField(auth, "access_token")
	}
	return authOuterAccessToken(auth)
}

func authMatchesTokenPartition(auth *Auth, token string) bool {
	token = strings.TrimSpace(token)
	if auth == nil || token == "" {
		return false
	}
	return authAccessToken(auth) == token || authOuterAccessToken(auth) == token
}

func authRefreshToken(auth *Auth) string {
	if token := authMetadataString(auth, "refresh_token"); token != "" {
		return token
	}
	return authMetadataString(auth, "refreshToken")
}

func authDisallowsRefresh(auth *Auth) bool {
	if auth == nil {
		return true
	}
	if IsCodexUseSIWC(auth) {
		return false
	}
	if explicitAuthKind(auth) == AuthKindAPIKey {
		return true
	}
	if auth.AuthKind() == AuthKindAPIKey {
		sourceKind := auth.AuthSourceKind()
		if sourceKind == AuthSourceFile || sourceKind == AuthSourceConfig {
			return true
		}
		if auth.Attributes != nil {
			if strings.TrimSpace(auth.Attributes[AttributeSourceBackend]) == AuthSourceFile ||
				strings.TrimSpace(auth.Attributes[AttributePath]) != "" ||
				strings.TrimSpace(auth.Attributes[AttributeAuthKind]) != "" {
				return true
			}
		}
	}
	return false
}

func authHasRefreshCredential(auth *Auth) bool {
	if authDisallowsRefresh(auth) {
		return false
	}
	if authMetadataString(auth, "refresh_token") != "" {
		return true
	}
	if authMetadataString(auth, "refreshToken") != "" {
		return true
	}
	if _, hasSIWC, _ := CodexSIWCNeedsRefresh(auth, time.Now()); hasSIWC {
		return true
	}
	// Meta exchanges its device token for a replacement API key after a 401.
	return auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "meta") &&
		(authMetadataString(auth, "dca_token") != "" || strings.TrimSpace(auth.Attributes["dca_token"]) != "")
}

// CredentialsChanged reports whether authentication credentials (tokens or API keys)
// differ between two Auth records.
func CredentialsChanged(existing, incoming *Auth) bool {
	if existing == nil || incoming == nil {
		return false
	}
	if secretGrantChanged(existing, incoming) {
		return true
	}
	existingUseSIWC, existingHasUseSIWC := parseBoolAny(existing.Metadata["use_siwc"])
	incomingUseSIWC, incomingHasUseSIWC := parseBoolAny(incoming.Metadata["use_siwc"])
	if existingHasUseSIWC != incomingHasUseSIWC || existingUseSIWC != incomingUseSIWC {
		return true
	}
	if existing.AuthKind() != incoming.AuthKind() || explicitAuthKind(existing) != explicitAuthKind(incoming) {
		return true
	}
	return false
}

func outerSecretGrantChanged(existing, incoming *Auth) bool {
	if existing == nil || incoming == nil {
		return false
	}
	if authOuterAccessToken(existing) != authOuterAccessToken(incoming) {
		return true
	}
	if authRefreshToken(existing) != authRefreshToken(incoming) {
		return true
	}
	existingIDToken := authMetadataString(existing, "id_token")
	if existingIDToken == "" {
		existingIDToken = authMetadataString(existing, "idToken")
	}
	incomingIDToken := authMetadataString(incoming, "id_token")
	if incomingIDToken == "" {
		incomingIDToken = authMetadataString(incoming, "idToken")
	}
	if existingIDToken != incomingIDToken {
		return true
	}
	existingKey := ""
	if existing.Attributes != nil {
		existingKey = existing.Attributes[AttributeAPIKey]
	}
	if existingKey == "" {
		existingKey = authMetadataString(existing, "api_key")
	}
	incomingKey := ""
	if incoming.Attributes != nil {
		incomingKey = incoming.Attributes[AttributeAPIKey]
	}
	if incomingKey == "" {
		incomingKey = authMetadataString(incoming, "api_key")
	}
	return existingKey != incomingKey
}

func outerCredentialsChanged(existing, incoming *Auth) bool {
	if existing == nil || incoming == nil {
		return false
	}
	if outerSecretGrantChanged(existing, incoming) {
		return true
	}
	return existing.AuthKind() != incoming.AuthKind()
}

func secretGrantChanged(existing, incoming *Auth) bool {
	if existing == nil || incoming == nil {
		return false
	}
	if outerSecretGrantChanged(existing, incoming) {
		return true
	}
	if authAccessToken(existing) != authAccessToken(incoming) {
		return true
	}
	if authSIWCTokenField(existing, "access_token") != authSIWCTokenField(incoming, "access_token") ||
		authSIWCTokenField(existing, "refresh_token") != authSIWCTokenField(incoming, "refresh_token") ||
		authSIWCTokenField(existing, "id_token") != authSIWCTokenField(incoming, "id_token") ||
		authSIWCTokenField(existing, "client_id") != authSIWCTokenField(incoming, "client_id") {
		return true
	}
	return false
}

func isSIWCRefreshFailure(err error) bool {
	if err == nil {
		return false
	}
	var marker interface{ IsSIWCRefreshError() bool }
	if errors.As(err, &marker) && marker != nil && marker.IsSIWCRefreshError() {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "siwc") || strings.Contains(lower, "openai oauth token request failed")
}

func recordRejectedRefreshTokens(auth *Auth, err error) {
	if auth == nil || err == nil {
		return
	}
	outerRT := authRefreshToken(auth)
	siwcRT := authSIWCTokenField(auth, "refresh_token")
	// A cloned credential may still carry the previous refresh's patch.
	// Only attribute errors from this acquisition to its recorded partitions.
	if patch := auth.CodexRefreshPatch; patch != nil && (errors.Is(err, patch.OuterError()) || errors.Is(err, patch.SIWCError())) {
		outerErr, siwcErr := auth.codexRefreshErrors(nil)
		if outerErr != nil && isTerminalRefreshError(auth, outerErr) {
			auth.RejectedRefreshToken = outerRT
		}
		if siwcErr != nil && isTerminalRefreshError(auth, siwcErr) {
			auth.RejectedSIWCRefreshToken = siwcRT
		}
		return
	}
	var partErr interface {
		OuterRefreshError() error
		SIWCRefreshError() error
	}
	if errors.As(err, &partErr) && partErr != nil {
		outerErr := partErr.OuterRefreshError()
		siwcErr := partErr.SIWCRefreshError()
		if outerErr != nil && isTerminalRefreshError(auth, outerErr) && outerRT != "" {
			auth.RejectedRefreshToken = outerRT
		}
		if siwcErr != nil && isTerminalRefreshError(auth, siwcErr) && siwcRT != "" {
			auth.RejectedSIWCRefreshToken = siwcRT
		}
		return
	}
	if isSIWCRefreshFailure(err) && siwcRT != "" {
		auth.RejectedSIWCRefreshToken = siwcRT
		return
	}
	if outerRT != "" {
		auth.RejectedRefreshToken = outerRT
		return
	}
	if siwcRT != "" {
		auth.RejectedSIWCRefreshToken = siwcRT
	}
}

func authHasAnyRejectedRefreshPartition(auth *Auth) bool {
	if auth == nil {
		return false
	}
	if auth.RejectedRefreshToken != "" && authRefreshToken(auth) == auth.RejectedRefreshToken {
		return true
	}
	if auth.RejectedSIWCRefreshToken != "" && authSIWCTokenField(auth, "refresh_token") == auth.RejectedSIWCRefreshToken {
		return true
	}
	return false
}

func authHasUnchangedRejectedRefreshToken(auth *Auth) bool {
	if auth == nil || !auth.RequiresSignIn {
		return false
	}
	outerRT := authRefreshToken(auth)
	siwcRT := authSIWCTokenField(auth, "refresh_token")
	hasOuter := outerRT != ""
	hasSIWC := siwcRT != ""
	if !hasOuter && !hasSIWC {
		return true
	}
	if hasOuter && auth.RejectedRefreshToken != outerRT {
		return false
	}
	if hasSIWC && auth.RejectedSIWCRefreshToken != siwcRT {
		return false
	}
	return true
}

func applyPreservedRenewalState(existing, updated *Auth, mode updateAuthMode, now time.Time) {
	if updated == nil {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	// Switching a credential into a non-refreshable classification (such as explicit
	// API key) invalidates stale OAuth renewal failure/sign-in state from prior runs.
	if mode != updateModeRefresh && authDisallowsRefresh(updated) {
		updated.RequiresSignIn = false
		updated.RefreshError = nil
		updated.RejectedRefreshToken = ""
		updated.RejectedSIWCRefreshToken = ""
		updated.RenewalWarnedRefreshToken = ""
		updated.RenewalEventAt = time.Time{}
		updated.NextRefreshAfter = time.Time{}
		updated.RenewalVerified = false
		updated.LastRenewalVerifiedAt = time.Time{}
		if existing == nil || !authDisallowsRefresh(existing) || secretGrantChanged(existing, updated) {
			updated.AdoptedAt = now
			updated.AdoptedGrantHash = AuthGrantFingerprint(updated)
			updated.InferenceVerified = false
			updated.LastInferenceVerifiedAt = time.Time{}
		} else {
			updated.AdoptedAt = existing.AdoptedAt
			if updated.AdoptedAt.IsZero() {
				updated.AdoptedAt = now
			}
			if existing.AdoptedGrantHash != "" {
				updated.AdoptedGrantHash = existing.AdoptedGrantHash
			} else {
				updated.AdoptedGrantHash = AuthGrantFingerprint(updated)
			}
			updated.InferenceVerified = existing.InferenceVerified
			updated.LastInferenceVerifiedAt = existing.LastInferenceVerifiedAt
		}
		return
	}
	patch := updated.CodexRefreshPatch
	unchangedRefresh := existing != nil && patch != nil && !patch.UpstreamRefreshed() &&
		!patch.RefreshedOuter() && !patch.RefreshedSIWC() && patch.OuterError() == nil && patch.SIWCError() == nil &&
		!secretGrantChanged(existing, updated)
	// Unchanged refreshes follow the existing-grant path below, not disk adoption.
	if mode == updateModeRefresh && !unchangedRefresh {
		outerErr, siwcErr := updated.codexRefreshErrors(existing)
		currentOuterRT := authRefreshToken(updated)
		currentSIWCRT := authSIWCTokenField(updated, "refresh_token")
		outerTerminal := outerErr != nil && isTerminalRefreshError(updated, outerErr)
		siwcTerminal := siwcErr != nil && isTerminalRefreshError(updated, siwcErr)
		preservedRejectedOuter := existing != nil && existing.RejectedRefreshToken != "" && currentOuterRT == existing.RejectedRefreshToken
		preservedRejectedSIWC := existing != nil && existing.RejectedSIWCRefreshToken != "" && currentSIWCRT == existing.RejectedSIWCRefreshToken
		if outerTerminal || siwcTerminal || preservedRejectedOuter || preservedRejectedSIWC {
			updated.RequiresSignIn = true
			updated.RenewalVerified = false
			updated.LastRenewalVerifiedAt = time.Time{}
			if outerTerminal {
				updated.RejectedRefreshToken = authRefreshToken(updated)
				updated.RefreshError = sanitizeRenewalError(updated, outerErr)
			} else if preservedRejectedOuter {
				updated.RejectedRefreshToken = existing.RejectedRefreshToken
			} else {
				updated.RejectedRefreshToken = ""
			}
			if siwcTerminal {
				updated.RejectedSIWCRefreshToken = authSIWCTokenField(updated, "refresh_token")
				updated.RefreshError = sanitizeRenewalError(updated, siwcErr)
			} else if preservedRejectedSIWC {
				updated.RejectedSIWCRefreshToken = existing.RejectedSIWCRefreshToken
			} else {
				updated.RejectedSIWCRefreshToken = ""
			}
			if updated.RefreshError == nil && existing != nil {
				updated.RefreshError = cloneError(existing.RefreshError)
			}
			if existing != nil && !existing.RenewalEventAt.IsZero() {
				updated.RenewalEventAt = existing.RenewalEventAt
			} else {
				updated.RenewalEventAt = now
			}
			if existing != nil && !existing.AdoptedAt.IsZero() {
				updated.AdoptedAt = existing.AdoptedAt
			} else if updated.AdoptedAt.IsZero() {
				updated.AdoptedAt = now
			}
			if existing != nil && existing.AdoptedGrantHash != "" {
				updated.AdoptedGrantHash = existing.AdoptedGrantHash
			} else if updated.AdoptedGrantHash == "" {
				updated.AdoptedGrantHash = AuthGrantFingerprint(updated)
			}
			if existing != nil {
				updated.InferenceVerified = existing.InferenceVerified
				updated.LastInferenceVerifiedAt = existing.LastInferenceVerifiedAt
			}
			return
		}
		upstreamVerified := updated.CodexRefreshPatch == nil || updated.CodexRefreshPatch.UpstreamRefreshed()
		if !upstreamVerified {
			// Disk-only credential adoption during Refresh: treat as a newly loaded grant awaiting its first renewal.
			updated.RequiresSignIn = false
			updated.RefreshError = nil
			updated.RejectedRefreshToken = ""
			updated.RejectedSIWCRefreshToken = ""
			updated.RenewalWarnedRefreshToken = ""
			updated.RenewalEventAt = time.Time{}
			updated.AdoptedAt = now
			updated.AdoptedGrantHash = AuthGrantFingerprint(updated)
			updated.InferenceVerified = false
			updated.LastInferenceVerifiedAt = time.Time{}
			updated.RenewalVerified = false
			updated.LastRenewalVerifiedAt = time.Time{}
			return
		}
		updated.RequiresSignIn = false
		updated.RefreshError = nil
		updated.RejectedRefreshToken = ""
		updated.RejectedSIWCRefreshToken = ""
		updated.RenewalWarnedRefreshToken = ""
		updated.RenewalEventAt = time.Time{}
		if existing != nil && !existing.AdoptedAt.IsZero() {
			updated.AdoptedAt = existing.AdoptedAt
		} else if updated.AdoptedAt.IsZero() {
			updated.AdoptedAt = now
		}
		if existing != nil && existing.AdoptedGrantHash != "" {
			updated.AdoptedGrantHash = existing.AdoptedGrantHash
		} else if existing != nil {
			updated.AdoptedGrantHash = AuthGrantFingerprint(existing)
		} else if updated.AdoptedGrantHash == "" {
			updated.AdoptedGrantHash = AuthGrantFingerprint(updated)
		}
		if existing != nil {
			updated.InferenceVerified = existing.InferenceVerified
			updated.LastInferenceVerifiedAt = existing.LastInferenceVerifiedAt
		}
		updated.RenewalVerified = true
		updated.LastRenewalVerifiedAt = now
		return
	}
	if existing == nil {
		if updated.AdoptedAt.IsZero() {
			updated.AdoptedAt = now
		}
		if updated.AdoptedGrantHash == "" {
			updated.AdoptedGrantHash = AuthGrantFingerprint(updated)
		}
		return
	}
	if secretGrantChanged(existing, updated) {
		rejectedOuterUnchanged := existing.RejectedRefreshToken != "" && authRefreshToken(updated) == existing.RejectedRefreshToken
		rejectedSIWCUnchanged := existing.RejectedSIWCRefreshToken != "" && authSIWCTokenField(updated, "refresh_token") == existing.RejectedSIWCRefreshToken
		sameRejectedRefresh := existing.RequiresSignIn && (rejectedOuterUnchanged || rejectedSIWCUnchanged)
		if !sameRejectedRefresh {
			updated.RequiresSignIn = false
			updated.RefreshError = nil
			updated.RejectedRefreshToken = ""
			updated.RejectedSIWCRefreshToken = ""
			updated.RenewalWarnedRefreshToken = ""
			updated.RenewalEventAt = time.Time{}
			updated.AdoptedAt = now
			updated.AdoptedGrantHash = AuthGrantFingerprint(updated)
			updated.InferenceVerified = false
			updated.LastInferenceVerifiedAt = time.Time{}
			updated.RenewalVerified = false
			updated.LastRenewalVerifiedAt = time.Time{}
			return
		}
		if authAccessToken(updated) != authAccessToken(existing) || authOuterAccessToken(updated) != authOuterAccessToken(existing) {
			updated.RequiresSignIn = existing.RequiresSignIn
			updated.RefreshError = cloneError(existing.RefreshError)
			if rejectedOuterUnchanged {
				updated.RejectedRefreshToken = existing.RejectedRefreshToken
			} else {
				updated.RejectedRefreshToken = ""
			}
			if rejectedSIWCUnchanged {
				updated.RejectedSIWCRefreshToken = existing.RejectedSIWCRefreshToken
			} else {
				updated.RejectedSIWCRefreshToken = ""
			}
			updated.RenewalWarnedRefreshToken = existing.RenewalWarnedRefreshToken
			updated.RenewalEventAt = existing.RenewalEventAt
			updated.AdoptedAt = now
			updated.AdoptedGrantHash = AuthGrantFingerprint(updated)
			updated.InferenceVerified = false
			updated.LastInferenceVerifiedAt = time.Time{}
			updated.RenewalVerified = false
			updated.LastRenewalVerifiedAt = time.Time{}
			if exp, ok := updated.AccessTokenExpirationTime(); ok && !exp.IsZero() && exp.After(now) {
				updated.NextRefreshAfter = exp
			}
			return
		}
		updated.RequiresSignIn = existing.RequiresSignIn
		updated.RefreshError = cloneError(existing.RefreshError)
		if rejectedOuterUnchanged {
			updated.RejectedRefreshToken = existing.RejectedRefreshToken
		} else {
			updated.RejectedRefreshToken = ""
		}
		if rejectedSIWCUnchanged {
			updated.RejectedSIWCRefreshToken = existing.RejectedSIWCRefreshToken
		} else {
			updated.RejectedSIWCRefreshToken = ""
		}
		updated.RenewalWarnedRefreshToken = existing.RenewalWarnedRefreshToken
		updated.RenewalEventAt = existing.RenewalEventAt
		updated.AdoptedAt = existing.AdoptedAt
		if updated.AdoptedAt.IsZero() {
			updated.AdoptedAt = now
		}
		if existing.AdoptedGrantHash != "" {
			updated.AdoptedGrantHash = existing.AdoptedGrantHash
		} else {
			updated.AdoptedGrantHash = AuthGrantFingerprint(updated)
		}
		updated.InferenceVerified = existing.InferenceVerified
		updated.LastInferenceVerifiedAt = existing.LastInferenceVerifiedAt
		updated.RenewalVerified = existing.RenewalVerified
		updated.LastRenewalVerifiedAt = existing.LastRenewalVerifiedAt
		return
	}
	updated.RequiresSignIn = existing.RequiresSignIn
	updated.RefreshError = cloneError(existing.RefreshError)
	updated.RejectedRefreshToken = existing.RejectedRefreshToken
	updated.RejectedSIWCRefreshToken = existing.RejectedSIWCRefreshToken
	updated.RenewalWarnedRefreshToken = existing.RenewalWarnedRefreshToken
	updated.RenewalEventAt = existing.RenewalEventAt
	updated.AdoptedAt = existing.AdoptedAt
	if updated.AdoptedAt.IsZero() {
		updated.AdoptedAt = now
	}
	if existing.AdoptedGrantHash != "" {
		updated.AdoptedGrantHash = existing.AdoptedGrantHash
	} else {
		updated.AdoptedGrantHash = AuthGrantFingerprint(updated)
	}
	updated.InferenceVerified = existing.InferenceVerified
	updated.LastInferenceVerifiedAt = existing.LastInferenceVerifiedAt
	updated.RenewalVerified = existing.RenewalVerified
	updated.LastRenewalVerifiedAt = existing.LastRenewalVerifiedAt
}

func authSIWCTokenField(auth *Auth, key string) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	siwcMap, ok := auth.Metadata["siwc"].(map[string]any)
	if !ok || len(siwcMap) == 0 {
		return ""
	}
	val, _ := siwcMap[key].(string)
	return strings.TrimSpace(val)
}

func effectiveRejectedSIWCToken(a *Auth) string {
	if a == nil {
		return ""
	}
	siwcTok := authSIWCTokenField(a, "access_token")
	if siwcTok == "" {
		return ""
	}
	if a.RejectedSIWCAccessToken != "" && a.RejectedSIWCAccessToken == siwcTok {
		return siwcTok
	}
	if a.RejectedAccessToken != "" && a.RejectedAccessToken == siwcTok {
		return siwcTok
	}
	return ""
}

func shouldPreserveRejectedSIWCAccessToken(existing, updated *Auth) (string, bool) {
	rejectedSIWC := effectiveRejectedSIWCToken(existing)
	if rejectedSIWC == "" || updated == nil {
		return "", false
	}
	if authSIWCTokenField(updated, "access_token") == rejectedSIWC {
		return rejectedSIWC, true
	}
	return "", false
}

func applyPreservedRejectedTokens(existing, updated *Auth, isRefresh bool) {
	if updated == nil {
		return
	}
	if rejectedSIWC, ok := shouldPreserveRejectedSIWCAccessToken(existing, updated); ok {
		updated.RejectedSIWCAccessToken = rejectedSIWC
	} else {
		updated.RejectedSIWCAccessToken = ""
	}
	if shouldPreserveRejectedAccessToken(existing, updated, isRefresh) {
		updated.RejectedAccessToken = existing.RejectedAccessToken
	} else if IsCodexUseSIWC(updated) && updated.RejectedSIWCAccessToken != "" {
		updated.RejectedAccessToken = updated.RejectedSIWCAccessToken
	} else {
		updated.RejectedAccessToken = ""
	}
}

func recordRejectedTokenOnAuth(auth *Auth, failedToken string) bool {
	if auth == nil {
		return false
	}
	failedToken = strings.TrimSpace(failedToken)
	if failedToken == "" {
		return false
	}
	changed := false
	if siwcTok := authSIWCTokenField(auth, "access_token"); siwcTok != "" && siwcTok == failedToken {
		if auth.RejectedSIWCAccessToken != failedToken {
			auth.RejectedSIWCAccessToken = failedToken
			changed = true
		}
	}
	if (authAccessToken(auth) == failedToken || authOuterAccessToken(auth) == failedToken) && auth.RejectedAccessToken != failedToken {
		auth.RejectedAccessToken = failedToken
		changed = true
	}
	return changed
}

func shouldPreserveRejectedAccessToken(existing, updated *Auth, isRefresh bool) bool {
	if existing == nil || updated == nil {
		return false
	}
	rejected := strings.TrimSpace(existing.RejectedAccessToken)
	if rejected == "" {
		return false
	}
	existingSIWC := authSIWCTokenField(existing, "access_token")
	if existingSIWC != "" && existingSIWC == rejected {
		return authSIWCTokenField(updated, "access_token") == rejected
	}
	existingOuter := authOuterAccessToken(existing)
	if existingOuter != "" && existingOuter == rejected {
		if authOuterAccessToken(updated) != rejected {
			return false
		}
		if !isRefresh {
			return true
		}
		if updated.CodexRefreshPatch != nil {
			return !updated.CodexRefreshPatch.RefreshedOuter()
		}
		if (existing.RejectedRefreshToken != "" && authRefreshToken(updated) == existing.RejectedRefreshToken) ||
			existing.RequiresSignIn || updated.RequiresSignIn {
			return true
		}
		return false
	}
	return false
}

// ClearUnauthorizedModelStates resets model states whose last error was an unauthorized failure.
func ClearUnauthorizedModelStates(auth *Auth, now time.Time) []string {
	return clearUnauthorizedModelStates(auth, now)
}

// devinQuotaRevalidateInterval bounds how often a quota-exhausted Devin
// credential re-queries upstream status for early restoration (issue #6690).
const devinQuotaRevalidateInterval = time.Hour

// devinActiveModelQuotaNextRecoverAt returns the earliest recovery timestamp
// among active model-scoped Devin daily/weekly quota exhaustion states
// (used when devin.model-level-cooling is enabled).
func devinActiveModelQuotaNextRecoverAt(a *Auth, now time.Time) (time.Time, bool) {
	if a == nil || !strings.EqualFold(strings.TrimSpace(a.Provider), "devin") {
		return time.Time{}, false
	}
	var earliest time.Time
	for _, state := range a.ModelStates {
		if state == nil || state.Status == StatusDisabled {
			continue
		}
		if !state.Quota.Exceeded || strings.TrimSpace(state.Quota.Reason) != "quota" || !state.Quota.NextRecoverAt.After(now) {
			continue
		}
		if !isDevinQuotaExhaustionMessage(devinStateErrorText(state)) {
			continue
		}
		if earliest.IsZero() || state.Quota.NextRecoverAt.Before(earliest) {
			earliest = state.Quota.NextRecoverAt
		}
	}
	if earliest.IsZero() {
		return time.Time{}, false
	}
	return earliest, true
}

// DevinQuotaRevalidateAt returns the next quota revalidation instant for a
// Devin auth under an active credential quota or model-scoped Devin quota
// exhaustion. Devin session tokens never expire, so without this the
// auto-refresh loop would never re-observe quota and early restoration could
// never be detected. It is scoped strictly to the exhausted state; healthy
// credentials are unaffected.
func DevinQuotaRevalidateAt(a *Auth, now time.Time) (time.Time, bool) {
	if a == nil || !strings.EqualFold(strings.TrimSpace(a.Provider), "devin") || authDisallowsRefresh(a) {
		return time.Time{}, false
	}
	var recoverAt time.Time
	if a.Quota.Exceeded && a.Quota.Reason == "credential_quota" && a.Quota.NextRecoverAt.After(now) {
		recoverAt = a.Quota.NextRecoverAt
	} else if modelRecover, ok := devinActiveModelQuotaNextRecoverAt(a, now); ok {
		recoverAt = modelRecover
	} else {
		return time.Time{}, false
	}
	since := a.EffectiveLastRefreshedAt()
	if since.IsZero() {
		since = a.Quota.ObservedAt
	}
	if since.IsZero() {
		return now, true
	}
	next := since.Add(devinQuotaRevalidateInterval)
	if next.After(recoverAt) {
		next = recoverAt
	}
	return next, true
}

// devinModelQuotaStateRestorable reports whether a model-scoped Devin
// daily/weekly quota exhaustion state is eligible for early restoration by a
// quota observation recorded at observedAt. Comparing against the model's own
// UpdatedAt prevents unrelated sibling traffic (such as free-model successes)
// from invalidating a valid quota restoration observation.
func devinModelQuotaStateRestorable(state *ModelState, observedAt, now time.Time) bool {
	if state == nil || state.Status == StatusDisabled {
		return false
	}
	if !state.Quota.Exceeded || strings.TrimSpace(state.Quota.Reason) != "quota" || !state.Quota.NextRecoverAt.After(now) {
		return false
	}
	if !isDevinQuotaExhaustionMessage(devinStateErrorText(state)) {
		return false
	}
	if !state.UpdatedAt.IsZero() && observedAt.Before(state.UpdatedAt) {
		return false
	}
	return true
}

// devinQuotaObservationRestored reports whether the refreshed auth carries a
// newer Devin quota observation confirming daily and weekly quota are
// available again while existing is under an active credential quota or
// model-scoped Devin quota exhaustion. The observation must be strictly newer
// than the stored snapshot and no older than the exhausted state being
// restored, so a stale or replayed refresh can never resurrect an exhausted
// credential or model.
func devinQuotaObservationRestored(auth, existing *Auth, now time.Time) bool {
	if auth == nil || existing == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(existing.Provider), "devin") {
		return false
	}
	observedAt := auth.Quota.ObservedAt
	if observedAt.IsZero() || observedAt.After(now) {
		return false
	}
	if !observedAt.After(existing.Quota.ObservedAt) {
		return false
	}
	daily, okDaily := devinRemainingPercent(auth.Quota.Signals["daily_quota_remaining_percent"])
	weekly, okWeekly := devinRemainingPercent(auth.Quota.Signals["weekly_quota_remaining_percent"])
	if !okDaily || !okWeekly || daily <= 0 || weekly <= 0 {
		return false
	}
	if existing.Quota.Exceeded && existing.Quota.Reason == "credential_quota" && existing.Quota.NextRecoverAt.After(now) {
		return existing.UpdatedAt.IsZero() || !observedAt.Before(existing.UpdatedAt)
	}
	for _, state := range existing.ModelStates {
		if devinModelQuotaStateRestorable(state, observedAt, now) {
			return true
		}
	}
	return false
}

// ApplyDevinQuotaRestoration releases a Devin credential-wide or model-scoped
// daily/weekly quota cooldown early when the refreshed auth carries an
// authoritative, newer observation showing both usage quotas available again
// (issues #6690, #8682). It never touches unauthorized failures, non-quota
// failure states, independent shadow cooldowns, or unrelated model cooldowns;
// surviving cooldowns remain governed by aggregated availability recomputation.
func ApplyDevinQuotaRestoration(auth, existing *Auth, now time.Time) bool {
	if !devinQuotaObservationRestored(auth, existing, now) {
		return false
	}
	if hasUnauthorizedAuthFailure(existing) {
		return false
	}
	if existing.Quota.Exceeded && existing.Quota.Reason == "credential_quota" && existing.Quota.NextRecoverAt.After(now) {
		releaseCredentialQuota(auth, existing, now, true)
		return true
	}
	observedAt := auth.Quota.ObservedAt
	released := false
	for model, state := range auth.ModelStates {
		existingState := existing.ModelStates[model]
		if existingState == nil {
			existingState = state
		}
		if !devinModelQuotaStateRestorable(state, observedAt, now) || !devinModelQuotaStateRestorable(existingState, observedAt, now) {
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
			released = true
			continue
		}
		resetModelState(state, now)
		released = true
	}
	if !released {
		return false
	}
	// Clear aggregated top-level quota before recomputing from remaining model
	// states so releasing the last quota-blocked model does not leave a stale
	// auth-level quota block behind (RecoveryStageAt / hasActiveQuotaBlock).
	applyCooldownFields(&auth.Quota, QuotaState{})
	updateAggregatedAvailability(auth, now)
	if !auth.Unavailable && auth.Status == StatusError {
		auth.Status = StatusActive
		auth.StatusMessage = ""
		auth.LastError = nil
	}
	return true
}

// releaseCredentialQuota clears an auth-level credential_quota cooldown on auth.
// Model states wrapped by credential_quota propagation have their independent
// shadow cooldown reinstated (if still live) or are reset, while an independent
// auth-level force cooldown recorded on existing is preserved. When
// includeLegacyUnwrappedQuota is true, unwrapped "quota" model states are also
// cleared (used by legacy Devin quota restoration).
func releaseDisabledModelWrap(state *ModelState, now time.Time) {
	if state == nil || state.Status != StatusDisabled {
		return
	}
	prevLastError := state.LastError
	prevStatusMessage := state.StatusMessage
	prevUnavailable := state.Unavailable
	hadActiveShadow := isModelStateActiveCooldown(state.credentialQuotaShadow, now)
	keepIndefinite := !hadActiveShadow && isIndefiniteDisabledModelFailure(state, prevLastError, prevStatusMessage, prevUnavailable)
	releaseModelWrap(state, now)
	state.Status = StatusDisabled
	if keepIndefinite {
		state.LastError = cloneError(prevLastError)
		state.StatusMessage = prevStatusMessage
		state.Unavailable = prevUnavailable
	}
}

func releaseCredentialQuota(auth, existing *Auth, now time.Time, includeLegacyUnwrappedQuota bool) {
	prevLastError := auth.LastError
	prevStatusMessage := auth.StatusMessage
	applyCooldownFields(&auth.Quota, QuotaState{})
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		reason := strings.TrimSpace(state.Quota.Reason)
		wrapped := state.credentialQuotaPropagated || reason == "credential_quota"
		if !state.Quota.Exceeded || (!wrapped && (!includeLegacyUnwrappedQuota || reason != "quota")) {
			continue
		}
		if state.Status == StatusDisabled {
			releaseDisabledModelWrap(state, now)
			continue
		}
		// A wrapped sibling carries its independent layer in the shadow. Reinstate that exact block (if still live) instead of erasing it; pure propagation targets (no shadow) fully release. Deadline or status heuristics cannot recover this provenance reliably.
		releaseModelWrap(state, now)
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
	}
	retryUntil := laterTime(auth.credentialRetryAfter, auth.nonQuotaCooldownUntil)
	if retryUntil.After(now) {
		auth.Unavailable = true
		if auth.NextRetryAfter.Before(retryUntil) {
			auth.NextRetryAfter = retryUntil
		}
		auth.Status = StatusError
		if auth.nonQuotaCooldownUntil.After(now) && prevLastError != nil && !isQuotaCooldownResultError(prevLastError) &&
			isRefreshClearableCredentialError(prevLastError) &&
			(!auth.nonAuthCredentialRetryAfter.After(now) || auth.nonQuotaCooldownUntil.After(auth.nonAuthCredentialRetryAfter)) {
			if auth.nonQuotaCooldownUntil.After(auth.authCredentialRebindUntil) {
				auth.authCredentialRebindUntil = auth.nonQuotaCooldownUntil
			}
			if auth.LastError == nil {
				auth.LastError = cloneError(prevLastError)
				if prevStatusMessage != "" {
					auth.StatusMessage = prevStatusMessage
				} else {
					auth.StatusMessage = prevLastError.Message
				}
			}
		}
		if auth.LastError == nil && auth.nonAuthCredentialLastError != nil && (auth.nonAuthCredentialRetryAfter.After(now) || auth.nonQuotaCooldownUntil.After(now)) {
			auth.LastError = cloneError(auth.nonAuthCredentialLastError)
			auth.StatusMessage = auth.nonAuthCredentialLastError.Message
		} else if auth.LastError == nil && auth.nonQuotaCooldownUntil.After(now) && prevLastError != nil && !isQuotaCooldownResultError(prevLastError) {
			auth.LastError = cloneError(prevLastError)
			if prevStatusMessage != "" {
				auth.StatusMessage = prevStatusMessage
			} else {
				auth.StatusMessage = prevLastError.Message
			}
		}
	}
	nonQuotaSeq := auth.nonQuotaCooldownRecordedSeq
	if existing != nil && existing.nonQuotaCooldownRecordedSeq > nonQuotaSeq {
		nonQuotaSeq = existing.nonQuotaCooldownRecordedSeq
	}
	auth.quotaRecordedSeq = 0
	if independentForce.After(now) || retryUntil.After(now) {
		auth.cooldownRecordedSeq = nonQuotaSeq
		auth.nonQuotaCooldownRecordedSeq = nonQuotaSeq
	} else {
		if nonQuotaSeq > auth.cooldownExpiredSeq {
			auth.cooldownExpiredSeq = nonQuotaSeq
		}
		auth.cooldownRecordedSeq = 0
		auth.nonQuotaCooldownRecordedSeq = 0
		if !auth.nonQuotaCooldownUntil.After(now) {
			auth.nonQuotaCooldownUntil = time.Time{}
		}
		if !auth.credentialRetryAfter.After(now) {
			auth.credentialRetryAfter = time.Time{}
		}
	}
}

// isDevinQuotaExhaustionMessage reports whether text is Devin's explicit
// daily/weekly usage-quota exhaustion message. It mirrors the executor's
// narrow classifier and is used only to tell credential-derived legacy
// "quota" states apart from genuine model-scoped rate limits.
func isDevinQuotaExhaustionMessage(text string) bool {
	lower := strings.ToLower(text)
	if !strings.Contains(lower, "quota") || !strings.Contains(lower, "exhausted") {
		return false
	}
	return strings.Contains(lower, "weekly") || strings.Contains(lower, "daily")
}

func devinRecordErrorText(record CooldownStateRecord) string {
	if record.LastError != nil && strings.TrimSpace(record.LastError.Message) != "" {
		return record.LastError.Message
	}
	return ""
}

func devinStateErrorText(state *ModelState) string {
	if state == nil {
		return ""
	}
	if state.LastError != nil && strings.TrimSpace(state.LastError.Message) != "" {
		return state.LastError.Message
	}
	return state.StatusMessage
}

// devinRemainingPercent parses a Devin quota signal such as "55%".
func devinRemainingPercent(raw string) (int64, bool) {
	value, errParse := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), "%")), 10, 64)
	if errParse != nil {
		return 0, false
	}
	return value, true
}

func isUnauthorizedModelError(err *Error) bool {
	if err == nil {
		return false
	}
	return err.StatusCode() == http.StatusUnauthorized ||
		strings.EqualFold(err.Code, "unauthorized") ||
		isUnauthorizedError(err) ||
		isInvalidGrantResultError(err)
}

func isUnauthorizedModelState(state *ModelState) bool {
	if state == nil {
		return false
	}
	if isUnauthorizedModelError(state.LastError) {
		return true
	}
	if state.NonQuota != nil && isUnauthorizedModelError(state.NonQuota.Error) {
		return true
	}
	return strings.Contains(strings.ToLower(state.StatusMessage), "unauthorized") ||
		isInvalidGrantErrorMessage(state.StatusMessage)
}

func clearUnauthorizedModelErrorFields(state *ModelState, now time.Time, fallbackStatus string) {
	if state == nil {
		return
	}
	if isUnauthorizedModelError(state.LastError) {
		state.LastError = nil
	}
	if strings.Contains(strings.ToLower(state.StatusMessage), "unauthorized") || isInvalidGrantErrorMessage(state.StatusMessage) {
		state.StatusMessage = fallbackStatus
	}
	if state.NonQuota != nil && isUnauthorizedModelError(state.NonQuota.Error) {
		if state.NonQuota.ForceUntil.After(now) || state.NonQuota.Challenge.Exceeded {
			state.NonQuota.Error = nil
		} else {
			state.NonQuota = nil
		}
	}
}

func clearUnauthorizedModelStates(auth *Auth, now time.Time) []string {
	if auth == nil || len(auth.ModelStates) == 0 {
		return nil
	}
	var resumed []string
	anyChanged := false
	for model, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		isUnauth := isUnauthorizedModelState(state)
		shadowUnauth := state.credentialQuotaShadow != nil && isUnauthorizedModelState(state.credentialQuotaShadow)
		if !isUnauth && !shadowUnauth {
			continue
		}
		anyChanged = true
		if (state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota") &&
			(!state.Quota.Exceeded || (!state.Quota.NextRecoverAt.IsZero() && !state.Quota.NextRecoverAt.After(now))) {
			if shadow := state.credentialQuotaShadow; shadow != nil && isModelStateActiveCooldown(shadow, now) {
				prevState := state.cloneShallow()
				*state = *shadow.cloneShallow()
				preserveModelStateRecoveryWatermarks(state, prevState)
				state.UpdatedAt = now
				isUnauth = isUnauthorizedModelState(state)
				shadowUnauth = false
				if !isUnauth {
					continue
				}
			}
		}
		if state.Quota.Exceeded && (state.Quota.NextRecoverAt.IsZero() || state.Quota.NextRecoverAt.After(now)) {
			if shadowUnauth {
				shadow := state.credentialQuotaShadow
				shadowHasQuota := shadow.Quota.Exceeded && shadow.Quota.NextRecoverAt.After(now)
				shadowHasForce := shadow.forceCooldownUntil.After(now)
				shadowHasNonAuth := shadow.nonAuthNonQuotaCooldownUntil.After(now)
				if shadowHasQuota || shadowHasForce || shadowHasNonAuth {
					fallbackStatus := ""
					if shadowHasQuota {
						fallbackStatus = shadow.Quota.Reason
					} else if shadowHasForce {
						fallbackStatus = ErrorCodeForceCooldown
					}
					clearUnauthorizedModelErrorFields(shadow, now, fallbackStatus)
					shadowNext := time.Time{}
					if shadowHasQuota && shadow.Quota.NextRecoverAt.After(shadowNext) {
						shadowNext = shadow.Quota.NextRecoverAt
					}
					if shadowHasForce && shadow.forceCooldownUntil.After(shadowNext) {
						shadowNext = shadow.forceCooldownUntil
					}
					if shadowHasNonAuth && shadow.nonAuthNonQuotaCooldownUntil.After(shadowNext) {
						shadowNext = shadow.nonAuthNonQuotaCooldownUntil
					}
					shadowNonQuota := time.Time{}
					shadowNonCapacity := time.Time{}
					if shadowHasNonAuth {
						shadowNonQuota = shadow.nonAuthNonQuotaCooldownUntil
					}
					if shadow.nonAuthNonCapacityCooldownUntil.After(now) {
						shadowNonCapacity = shadow.nonAuthNonCapacityCooldownUntil
					}
					if shadowHasForce && !shadow.quotaForceCooldownUntil.Equal(shadow.forceCooldownUntil) {
						if shadow.forceCooldownUntil.After(shadowNonQuota) {
							shadowNonQuota = shadow.forceCooldownUntil
						}
						if shadow.forceCooldownUntil.After(shadowNonCapacity) {
							shadowNonCapacity = shadow.forceCooldownUntil
						}
					}
					shadow.nonQuotaCooldownUntil = shadowNonQuota
					shadow.nonCapacityCooldownUntil = shadowNonCapacity
					shadow.NextRetryAfter = shadowNext
					shadow.UpdatedAt = now
				} else {
					state.credentialQuotaShadow = nil
				}
			}
			if isUnauth {
				clearUnauthorizedModelErrorFields(state, now, state.Quota.Reason)
			}
			if !state.Quota.NextRecoverAt.IsZero() {
				effectiveNext := state.Quota.NextRecoverAt
				if state.forceCooldownUntil.After(effectiveNext) {
					effectiveNext = state.forceCooldownUntil
				}
				if (state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota") && auth.credQuotaForceUntil.After(effectiveNext) {
					effectiveNext = auth.credQuotaForceUntil
				}
				if state.nonAuthNonQuotaCooldownUntil.After(effectiveNext) {
					effectiveNext = state.nonAuthNonQuotaCooldownUntil
				}
				nonQuota := time.Time{}
				nonCapacity := time.Time{}
				if state.nonAuthNonQuotaCooldownUntil.After(now) {
					nonQuota = state.nonAuthNonQuotaCooldownUntil
				}
				if state.nonAuthNonCapacityCooldownUntil.After(now) {
					nonCapacity = state.nonAuthNonCapacityCooldownUntil
				}
				if state.forceCooldownUntil.After(now) && !state.quotaForceCooldownUntil.Equal(state.forceCooldownUntil) {
					if state.forceCooldownUntil.After(nonQuota) {
						nonQuota = state.forceCooldownUntil
					}
					if state.forceCooldownUntil.After(nonCapacity) {
						nonCapacity = state.forceCooldownUntil
					}
				}
				if state.credentialQuotaShadow != nil && isModelStateActiveCooldown(state.credentialQuotaShadow, now) {
					if state.credentialQuotaShadow.NextRetryAfter.After(effectiveNext) {
						effectiveNext = state.credentialQuotaShadow.NextRetryAfter
					}
					if state.credentialQuotaShadow.nonQuotaCooldownUntil.After(nonQuota) {
						nonQuota = state.credentialQuotaShadow.nonQuotaCooldownUntil
					}
					if state.credentialQuotaShadow.nonCapacityCooldownUntil.After(nonCapacity) {
						nonCapacity = state.credentialQuotaShadow.nonCapacityCooldownUntil
					}
				}
				state.nonQuotaCooldownUntil = nonQuota
				state.nonCapacityCooldownUntil = nonCapacity
				state.NextRetryAfter = effectiveNext
			}
			state.UpdatedAt = now
			continue
		}
		if state.forceCooldownUntil.After(now) || state.nonAuthNonQuotaCooldownUntil.After(now) {
			fallbackStatus := ""
			if state.forceCooldownUntil.After(now) {
				fallbackStatus = ErrorCodeForceCooldown
			}
			clearUnauthorizedModelErrorFields(state, now, fallbackStatus)
			effectiveNext := time.Time{}
			if state.forceCooldownUntil.After(now) {
				effectiveNext = state.forceCooldownUntil
			}
			if state.nonAuthNonQuotaCooldownUntil.After(effectiveNext) {
				effectiveNext = state.nonAuthNonQuotaCooldownUntil
			}
			state.NextRetryAfter = effectiveNext
			nonQuota := time.Time{}
			nonCapacity := time.Time{}
			if state.nonAuthNonQuotaCooldownUntil.After(now) {
				nonQuota = state.nonAuthNonQuotaCooldownUntil
			}
			if state.nonAuthNonCapacityCooldownUntil.After(now) {
				nonCapacity = state.nonAuthNonCapacityCooldownUntil
			}
			if state.forceCooldownUntil.After(now) && !state.quotaForceCooldownUntil.Equal(state.forceCooldownUntil) {
				if state.forceCooldownUntil.After(nonQuota) {
					nonQuota = state.forceCooldownUntil
				}
				if state.forceCooldownUntil.After(nonCapacity) {
					nonCapacity = state.forceCooldownUntil
				}
			}
			state.nonQuotaCooldownUntil = nonQuota
			state.nonCapacityCooldownUntil = nonCapacity
			state.UpdatedAt = now
			continue
		}
		resetModelState(state, now)
		resumed = append(resumed, model)
	}
	if anyChanged {
		updateAggregatedAvailability(auth, now)
	}
	return resumed
}

// reconcileAuthGrantCooldownAfterRefresh clears refresh-recoverable auth/grant
// credential cooldowns on auth while preserving any still-active non-auth
// credential cooldown (such as 403 VALIDATION_REQUIRED) or active quota layer.
// It reports whether an auth/grant retry layer was cleared.
func reconcileAuthGrantCooldownAfterRefresh(auth, existing *Auth, preserveNonAuth bool, now time.Time) bool {
	if auth == nil {
		return false
	}
	survivingNonAuth := time.Time{}
	survivingNonAuthRebind := time.Time{}
	var survivingNonAuthErr *Error
	if preserveNonAuth {
		if auth.nonAuthCredentialRetryAfter.After(now) {
			survivingNonAuth = auth.nonAuthCredentialRetryAfter
			survivingNonAuthErr = auth.nonAuthCredentialLastError
		}
		if existing != nil && existing.nonAuthCredentialRetryAfter.After(survivingNonAuth) && existing.nonAuthCredentialRetryAfter.After(now) {
			survivingNonAuth = existing.nonAuthCredentialRetryAfter
			if existing.nonAuthCredentialLastError != nil {
				survivingNonAuthErr = existing.nonAuthCredentialLastError
			}
		} else if existing != nil && survivingNonAuthErr == nil && existing.nonAuthCredentialLastError != nil && survivingNonAuth.After(now) {
			survivingNonAuthErr = existing.nonAuthCredentialLastError
		}
		if auth.nonAuthCredentialRebindUntil.After(now) {
			survivingNonAuthRebind = auth.nonAuthCredentialRebindUntil
		}
		if existing != nil && existing.nonAuthCredentialRebindUntil.After(survivingNonAuthRebind) && existing.nonAuthCredentialRebindUntil.After(now) {
			survivingNonAuthRebind = existing.nonAuthCredentialRebindUntil
		}
	}

	isAuthOrGrantErr := func(a *Auth, err *Error) bool {
		if err == nil {
			return false
		}
		return isUnauthorizedError(err) || isInvalidGrantResultError(err) || isTerminalRefreshError(a, err)
	}
	isAuthOrGrantFailure := (existing != nil && (hasUnauthorizedAuthFailure(existing) ||
		existing.RequiresSignIn ||
		(existing.RefreshError != nil && isTerminalRefreshError(existing, existing.RefreshError)) ||
		isAuthOrGrantErr(existing, existing.LastError))) ||
		isAuthOrGrantErr(auth, auth.LastError)

	hadAuthGrantCredRetry := auth.credentialRetryAfter.After(survivingNonAuth) ||
		auth.authCredentialRebindUntil.After(now) ||
		(existing != nil && (existing.credentialRetryAfter.After(survivingNonAuth) || existing.authCredentialRebindUntil.After(now)))

	if !isAuthOrGrantFailure && !hadAuthGrantCredRetry {
		if preserveNonAuth && survivingNonAuth.After(now) {
			if survivingNonAuth.After(auth.credentialRetryAfter) {
				auth.credentialRetryAfter = survivingNonAuth
			}
			auth.nonAuthCredentialRetryAfter = survivingNonAuth
			auth.nonAuthCredentialRebindUntil = survivingNonAuthRebind
			if survivingNonAuthErr != nil {
				auth.nonAuthCredentialLastError = cloneError(survivingNonAuthErr)
			}
			if survivingNonAuth.After(auth.nonQuotaCooldownUntil) {
				auth.nonQuotaCooldownUntil = survivingNonAuth
			}
			if existing != nil {
				if existing.forceCooldownUntil.After(auth.forceCooldownUntil) {
					auth.forceCooldownUntil = existing.forceCooldownUntil
				}
				auth.forceCooldownSeeded = existing.forceCooldownSeeded || auth.forceCooldownSeeded
				if existing.cooldownRecordedSeq > auth.cooldownRecordedSeq {
					auth.cooldownRecordedSeq = existing.cooldownRecordedSeq
				}
				if existing.quotaRecordedSeq > auth.quotaRecordedSeq {
					auth.quotaRecordedSeq = existing.quotaRecordedSeq
				}
				if existing.nonQuotaCooldownRecordedSeq > auth.nonQuotaCooldownRecordedSeq {
					auth.nonQuotaCooldownRecordedSeq = existing.nonQuotaCooldownRecordedSeq
				}
				auth.QuotaObservedAt = laterTime(auth.QuotaObservedAt, existing.QuotaObservedAt)
				if existing.availabilityRecoveredSeq > auth.availabilityRecoveredSeq {
					auth.availabilityRecoveredSeq = existing.availabilityRecoveredSeq
				}
				if existing.quotaResetSeq > auth.quotaResetSeq {
					auth.quotaResetSeq = existing.quotaResetSeq
				}
				if existing.cooldownExpiredSeq > auth.cooldownExpiredSeq {
					auth.cooldownExpiredSeq = existing.cooldownExpiredSeq
				}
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
			updateAggregatedAvailability(auth, now)
		}
		return false
	}

	if preserveNonAuth && existing != nil {
		if existing.forceCooldownUntil.After(auth.forceCooldownUntil) {
			auth.forceCooldownUntil = existing.forceCooldownUntil
		}
		auth.forceCooldownSeeded = existing.forceCooldownSeeded || auth.forceCooldownSeeded
		if existing.cooldownRecordedSeq > auth.cooldownRecordedSeq {
			auth.cooldownRecordedSeq = existing.cooldownRecordedSeq
		}
		if existing.quotaRecordedSeq > auth.quotaRecordedSeq {
			auth.quotaRecordedSeq = existing.quotaRecordedSeq
		}
		if existing.nonQuotaCooldownRecordedSeq > auth.nonQuotaCooldownRecordedSeq {
			auth.nonQuotaCooldownRecordedSeq = existing.nonQuotaCooldownRecordedSeq
		}
		auth.QuotaObservedAt = laterTime(auth.QuotaObservedAt, existing.QuotaObservedAt)
		if existing.availabilityRecoveredSeq > auth.availabilityRecoveredSeq {
			auth.availabilityRecoveredSeq = existing.availabilityRecoveredSeq
		}
		if existing.quotaResetSeq > auth.quotaResetSeq {
			auth.quotaResetSeq = existing.quotaResetSeq
		}
		if existing.cooldownExpiredSeq > auth.cooldownExpiredSeq {
			auth.cooldownExpiredSeq = existing.cooldownExpiredSeq
		}
	}

	auth.credentialRetryAfter = survivingNonAuth
	auth.authCredentialRebindUntil = time.Time{}
	auth.nonAuthCredentialRetryAfter = survivingNonAuth
	auth.nonAuthCredentialRebindUntil = survivingNonAuthRebind
	if survivingNonAuth.After(now) {
		auth.nonAuthCredentialLastError = cloneError(survivingNonAuthErr)
	} else {
		auth.nonAuthCredentialLastError = nil
	}

	survivingNonQuota := survivingNonAuth
	if preserveNonAuth && auth.forceCooldownUntil.After(survivingNonQuota) && !auth.quotaForceCooldownUntil.Equal(auth.forceCooldownUntil) {
		survivingNonQuota = auth.forceCooldownUntil
	}
	auth.nonQuotaCooldownUntil = survivingNonQuota

	hasActiveQuota := auth.Quota.Exceeded && auth.Quota.NextRecoverAt.After(now)
	hasSurvivingCredBlock := survivingNonAuth.After(now) || (preserveNonAuth && effectiveAuthForceUntil(auth).After(now))

	if hasSurvivingCredBlock {
		if isAuthOrGrantErr(auth, auth.LastError) || auth.LastError == nil {
			if survivingNonAuthErr != nil {
				auth.LastError = cloneError(survivingNonAuthErr)
				auth.StatusMessage = survivingNonAuthErr.Message
			} else {
				auth.LastError = nil
				if hasActiveQuota {
					auth.StatusMessage = auth.Quota.Reason
				} else if auth.StatusMessage == "" || strings.Contains(strings.ToLower(auth.StatusMessage), "unauthorized") || isInvalidGrantErrorMessage(auth.StatusMessage) {
					auth.StatusMessage = "cooldown"
				}
			}
		}
		auth.Status = StatusError
		auth.NextRetryAfter = time.Time{}
		updateAggregatedAvailability(auth, now)
		return true
	}

	if hasActiveQuota {
		auth.Unavailable = true
		auth.NextRetryAfter = auth.Quota.NextRecoverAt
		if activeAuthForce := effectiveAuthForceUntil(auth); activeAuthForce.After(auth.NextRetryAfter) {
			auth.NextRetryAfter = activeAuthForce
		}
		auth.LastError = nil
		auth.StatusMessage = auth.Quota.Reason
		return true
	}

	auth.Unavailable = false
	auth.NextRetryAfter = time.Time{}
	auth.cooldownRecordedSeq = 0
	auth.quotaRecordedSeq = 0
	auth.nonQuotaCooldownRecordedSeq = 0
	if !preserveNonAuth {
		auth.forceCooldownUntil = time.Time{}
		auth.quotaForceCooldownUntil = time.Time{}
	}
	auth.LastError = nil
	auth.StatusMessage = ""
	auth.Status = StatusActive
	return true
}

// RefreshHomeSelectionAfterUnauthorized only reuses a newer snapshot already
// installed by Home. It never refreshes or mutates Home-owned credentials.
func (m *Manager) RefreshHomeSelectionAfterUnauthorized(ctx context.Context, selection *HomeDispatchSelection, failedAuth *Auth) (*Auth, bool, error) {
	if m == nil || selection == nil {
		return nil, false, nil
	}
	current := selection.CloneAuth()
	if failedAuth == nil {
		failedAuth = current
	}
	if current != nil && failedAuth != nil && current.ID == failedAuth.ID {
		currentToken := authAccessTokenForRequest(ctx, current)
		failedToken := authAccessTokenForRequest(ctx, failedAuth)
		if currentToken != "" && failedToken != "" && currentToken != failedToken {
			return current, true, nil
		}
	}
	return current, false, nil
}

// RefreshAfterUnauthorized refreshes a local credential once after an upstream 401
// using the same rejection-marking and single-refresh rules as request execution.
func (m *Manager) RefreshAfterUnauthorized(ctx context.Context, auth *Auth, execErr error, alreadyTried bool, clientHeaders ...http.Header) (*Auth, bool) {
	ctx = m.withCodexClientRequest(ctx, false, true, clientHeaders...)
	return m.tryRefreshAfterUnauthorized(ctx, auth, execErr, alreadyTried, clientHeaders...)
}

func isUnauthorizedRefreshAttemptedError(err error) bool {
	var attempted interface{ IsUnauthorizedRefreshAttempted() bool }
	return errors.As(err, &attempted) && attempted.IsUnauthorizedRefreshAttempted()
}

func isAlternateTokenUnauthorizedError(err error) bool {
	var alt interface{ IsAlternateTokenUnauthorized() bool }
	if errors.As(err, &alt) && alt.IsAlternateTokenUnauthorized() {
		return true
	}
	var authErr *Error
	return errors.As(err, &authErr) && authErr != nil && authErr.Code == ErrorCodeAlternateTokenUnauthorized
}

// IsUnclassifiedUnauthorizedError reports whether err represents an
// uninspectable 401 unauthorized response that must neither trigger OAuth
// refresh nor cool down the credential.
func IsUnclassifiedUnauthorizedError(err error) bool {
	return isUnclassifiedUnauthorizedError(err)
}

func isUnclassifiedUnauthorizedError(err error) bool {
	var unclassified interface{ IsUnclassifiedUnauthorized() bool }
	if errors.As(err, &unclassified) && unclassified.IsUnclassifiedUnauthorized() {
		return true
	}
	var authErr *Error
	return errors.As(err, &authErr) && authErr != nil && authErr.Code == ErrorCodeUnclassifiedUnauthorized
}

func isTerminalUnauthorizedError(err error) bool {
	var terminal interface{ IsTerminalUnauthorized() bool }
	if errors.As(err, &terminal) && terminal.IsTerminalUnauthorized() {
		return true
	}
	var authErr *Error
	return errors.As(err, &authErr) && authErr != nil && authErr.Code == ErrorCodeTerminalUnauthorized
}

// tryRefreshAfterUnauthorized refreshes local OAuth credentials once after a
// 401 so the current auth can be retried before fallback/suspend.
func (m *Manager) tryRefreshAfterUnauthorized(ctx context.Context, auth *Auth, execErr error, alreadyTried bool, clientHeaders ...http.Header) (*Auth, bool) {
	refreshed, ok, _ := m.refreshAfterUnauthorizedForRequest(ctx, auth, execErr, alreadyTried, clientHeaders...)
	return refreshed, ok
}

func (m *Manager) refreshAfterUnauthorizedForRequest(ctx context.Context, auth *Auth, execErr error, alreadyTried bool, clientHeaders ...http.Header) (*Auth, bool, error) {
	if m == nil || auth == nil || execErr == nil {
		return auth, false, nil
	}
	lockAntigravityRequestAfterUnauthorized(ctx, auth.Provider, execErr)
	// Request-scoped and explicit hard-stop failures describe this request, not stale credentials.
	// Refreshing would turn a direct stop/error response into an implicit retry.
	if isRequestScopedError(execErr) || isRequestStopError(execErr) || isRequestTerminatedError(execErr) || isAntigravityTerminalPolicyStopError(auth.Provider, execErr) || isInvalidGrantError(execErr) || !isUnauthorizedError(execErr) {
		return auth, false, nil
	}
	// A 401 matched by a configured request-scoped rule is the rule's to handle: no rejection, no refresh.
	if _, ruleMatched := matchRequestScopedErrorAction(auth, execErr, m.requestScopedErrorConfig(ctx)); ruleMatched {
		return auth, false, nil
	}
	// An alternate/downscoped token 401 (e.g. Antigravity v1alpha aicode) or an
	// unclassified/unsafe 401 (e.g. truncated >4096B body or malformed JSON) must
	// never condemn the standard OAuth access token or trigger a standard OAuth refresh.
	if isAlternateTokenUnauthorizedError(execErr) || isUnclassifiedUnauthorizedError(execErr) || isTerminalUnauthorizedError(execErr) {
		return auth, false, nil
	}
	// If the executor already performed an in-session 401 refresh attempt, do not
	// mark stale pre-refresh tokens here or trigger a duplicate Manager refresh.
	if isUnauthorizedRefreshAttemptedError(execErr) {
		return auth, false, nil
	}
	if errOwnership := verifyAntigravityRequestCredential(ctx, auth.Provider, auth, false); errOwnership != nil {
		return auth, false, errOwnership
	}
	failedToken := authAccessTokenForRequest(ctx, auth, clientHeaders...)
	if failedToken != "" {
		m.markRejectedAccessToken(auth.ID, failedToken)
	}
	if alreadyTried || !authHasRefreshCredential(auth) || hasUnauthorizedAuthFailure(auth) {
		return auth, false, nil
	}
	log.Debugf("unauthorized response for %s (%s), refreshing credentials before fallback", auth.Provider, auth.ID)
	refreshed, errRefresh := m.refreshAuthForRequest(ctx, auth.ID, failedToken)
	if isAntigravityProvider(auth.Provider) && isAntigravityRevokedGrantError(errRefresh) {
		allowAntigravityUnboundFailoverOnRevokedGrant(ctx)
	}
	if isRequestStopError(errRefresh) || classifyAntigravityPolicyStopForProvider(auth.Provider, errRefresh) != antigravityPolicyStopNone {
		return auth, false, wrapRequestStopError(errRefresh)
	}
	if errRefresh != nil || refreshed == nil {
		log.Debugf("credential refresh before fallback failed for %s (%s): %v", auth.Provider, auth.ID, errRefresh)
		return auth, false, nil
	}
	if failedToken != "" && authAccessTokenForRequest(ctx, refreshed, clientHeaders...) == failedToken && (refreshed.RejectedAccessToken == failedToken || refreshed.RejectedSIWCAccessToken == failedToken) {
		return auth, false, nil
	}
	if errOwnership := verifyPreparedAntigravityCredential(ctx, auth.Provider, auth, refreshed); errOwnership != nil {
		return auth, false, errOwnership
	}
	return refreshed, true, nil
}

func invalidGrantBackoffDuration(failures int) time.Duration {
	if failures <= 1 {
		return invalidGrantBackoffBase
	}
	shift := failures - 1
	if shift > 10 {
		shift = 10
	}
	backoff := invalidGrantBackoffBase * time.Duration(1<<shift)
	if backoff > invalidGrantBackoffMax {
		return invalidGrantBackoffMax
	}
	return backoff
}

func (m *Manager) refreshAuth(ctx context.Context, id string) {
	_, _ = m.refreshAuthForRequest(withBackgroundRefresh(ctx), id, "")
}

// refreshAuthForRequest performs a synchronous credential refresh for the given auth.
// failedAccessToken lets concurrent callers reuse a refresh that already replaced the
// access token that produced the unauthorized response.
func (m *Manager) refreshAuthForRequest(ctx context.Context, id, failedAccessToken string) (*Auth, error) {
	return m.refreshAuthForRequestAtEpoch(ctx, id, failedAccessToken, 0)
}

type forceRefreshContextKey struct{}
type bulkForceRefreshContextKey struct{}

var errBulkRefreshAntigravityPaused = errors.New("antigravity: bulk refresh skipped for a suspended or rejected credential")

func (m *Manager) shouldSkipAntigravityBulkRefresh(auth *Auth) bool {
	return m.shouldSkipAntigravityTOSRefresh(auth) || (auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") && authHasUnchangedRejectedRefreshToken(auth))
}

// WithForceRefresh marks ctx as an explicit forced credential refresh.
func WithForceRefresh(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return baseauth.WithSkipRefreshReadiness(context.WithValue(ctx, forceRefreshContextKey{}, true))
}

// IsForceRefreshContext reports whether ctx carries an explicit forced credential refresh marker.
func IsForceRefreshContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, ok := ctx.Value(forceRefreshContextKey{}).(bool)
	return ok && v
}

func withForceRefresh(ctx context.Context) context.Context {
	return WithForceRefresh(ctx)
}

func isForceRefreshContext(ctx context.Context) bool {
	return IsForceRefreshContext(ctx)
}

func (m *Manager) markRejectedAccessToken(id, failedAccessToken string) {
	if m == nil || id == "" || failedAccessToken == "" {
		return
	}
	releaseMutation := m.lockAuthMutation(id)
	defer releaseMutation()
	m.mu.Lock()
	if current := m.auths[id]; current != nil && recordRejectedTokenOnAuth(current, failedAccessToken) {
		current.Generation++
		current.UpdatedAt = time.Now()
		m.auths[id] = current
		m.notifyAuthChangeLocked(id)
		if m.scheduler != nil {
			m.scheduler.upsertAuth(current.Clone())
		}
	}
	m.mu.Unlock()
}

var (
	errVerifyCredentialRemoved    = errors.New("credential removed before or during refresh")
	errVerifyCredentialSuperseded = errors.New("credential superseded before or during refresh")
)

// SetLazyAntigravityCatalogResolver installs the service-owned, demand-only catalog discovery callback.
func (m *Manager) SetLazyAntigravityCatalogResolver(f func(context.Context, string)) {
	m.mu.Lock()
	m.lazyAntigravityCatalog = f
	m.mu.Unlock()
}

func (m *Manager) lazyAntigravityCatalogEnabled() bool {
	if m == nil {
		return false
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	return cfg != nil && !cfg.Home.Enabled && cfg.Antigravity.RefreshMode == "lazy"
}

// EnsureLazyAntigravityCatalog may discover a cold catalog, but does not grant a route.
// The caller must resolve the model through the normal registry after it returns.
func (m *Manager) EnsureLazyAntigravityCatalog(ctx context.Context, model string) {
	if m == nil || ctx == nil || ctx.Err() != nil {
		return
	}
	if !m.lazyAntigravityCatalogEnabled() {
		return
	}
	m.mu.RLock()
	f := m.lazyAntigravityCatalog
	m.mu.RUnlock()
	if f != nil {
		f(ctx, model)
	}
}

// IsAuthAvailableForLazyCatalogDiscovery reports whether auth is currently eligible
// to serve model without disablement, unauthorized failure, or credential/model-level
// cooldown or unavailability. Access-token expiry is intentionally ignored because
// lazy catalog discovery refreshes expired credentials on demand.
func (m *Manager) IsAuthAvailableForLazyCatalogDiscovery(auth *Auth, model string, now time.Time) bool {
	if auth == nil {
		return false
	}
	checkModel := model
	if m != nil {
		if resolved := strings.TrimSpace(m.selectionModelForAuth(auth, model)); resolved != "" {
			checkModel = resolved
		}
	}
	blocked, _, _ := isAuthBlockedForModelWithOptions(nil, auth, checkModel, now, true)
	return !blocked
}

type lazyCatalogRefreshKey struct{}
type lazyCatalogExcludedAuthsKey struct{}

func withLazyAntigravityCatalogExcludedAuths(ctx context.Context, excluded map[string]struct{}) context.Context {
	if ctx == nil || len(excluded) == 0 {
		return ctx
	}
	cloned := make(map[string]struct{}, len(excluded))
	for id := range excluded {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			cloned[trimmed] = struct{}{}
		}
	}
	if len(cloned) == 0 {
		return ctx
	}
	return context.WithValue(ctx, lazyCatalogExcludedAuthsKey{}, cloned)
}

// IsLazyAntigravityCatalogAuthExcluded reports whether authID was already tried or
// excluded for the current request's lazy catalog discovery pass.
func IsLazyAntigravityCatalogAuthExcluded(ctx context.Context, authID string) bool {
	if ctx == nil {
		return false
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return false
	}
	excluded, _ := ctx.Value(lazyCatalogExcludedAuthsKey{}).(map[string]struct{})
	if len(excluded) == 0 {
		return false
	}
	_, ok := excluded[authID]
	return ok
}

// RefreshExpiredAntigravityForDiscovery rechecks the credential after acquiring the regular refresh lock.
func (m *Manager) RefreshExpiredAntigravityForDiscovery(ctx context.Context, a *Auth) (*Auth, error) {
	if a == nil || !strings.EqualFold(a.Provider, "antigravity") || m.antigravityRefreshPolicy(a).mode != "lazy" {
		return nil, errors.New("not a lazy Antigravity credential")
	}
	ctx = context.WithValue(ctx, lazyCatalogRefreshKey{}, true)
	return m.refreshAuthForRequestAtEpoch(ctx, a.ID, "", a.RegistrationEpoch)
}

func (m *Manager) refreshAuthForRequestAtEpoch(ctx context.Context, id, failedAccessToken string, registrationEpoch uint64) (*Auth, error) {
	return m.refreshAuthForRequestAtVersion(ctx, id, failedAccessToken, registrationEpoch, 0)
}

func (m *Manager) refreshAuthForRequestAtVersion(ctx context.Context, id, failedAccessToken string, registrationEpoch, credentialVersion uint64) (*Auth, error) {
	if m == nil {
		return nil, errors.New("auth manager is nil")
	}
	var onPersistDone func()
	ctx, onPersistDone = detachAutoRefreshPersistDone(ctx)
	forceRefresh := isForceRefreshContext(ctx)
	ctx = cliproxyexecutor.WithoutRequestProxyURL(ctx)
	if ctx == nil {
		ctx = context.Background()
	}
	if forceRefresh {
		ctx = withForceRefresh(ctx)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("auth id is empty")
	}
	if credentialVersion == 0 && failedAccessToken != "" {
		m.markRejectedAccessToken(id, failedAccessToken)
	}

	releaseRefresh, errLock := m.lockRefreshContext(ctx, id)
	if errLock != nil {
		return nil, errLock
	}
	defer releaseRefresh()

	m.mu.RLock()
	auth := m.auths[id].Clone()
	pendingJob := m.refreshJobs[id]
	isJobPending := auth != nil && pendingJob != nil && auth.NextRefreshAfter.Equal(pendingJob.pendingUntil)
	var exec ProviderExecutor
	store := m.store
	if auth != nil {
		// Use the same effective provider key as request execution so OpenAI-compat
		// auths registered under namespaced keys still resolve for refresh.
		exec, _ = m.executorLocked(executorKeyFromAuth(auth))
	}
	m.mu.RUnlock()
	if auth == nil {
		if credentialVersion != 0 {
			return nil, errVerifyCredentialRemoved
		}
		return nil, errors.New("auth or executor not found")
	}
	if bulk, _ := ctx.Value(bulkForceRefreshContextKey{}).(bool); bulk && m.shouldSkipAntigravityBulkRefresh(auth) {
		return nil, errBulkRefreshAntigravityPaused
	}
	plugin, supported := m.refreshRoute(auth, time.Now())
	if !supported {
		return nil, errors.New("auth does not support token refresh")
	}
	if exec == nil && plugin == nil {
		return nil, errors.New("auth or executor not found")
	}
	if plugin == nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		if resolver, okResolver := store.(interface {
			RefreshJournalFor(*Auth) (codex.RefreshJournal, error)
		}); okResolver {
			journal, errJournal := resolver.RefreshJournalFor(auth)
			if errJournal != nil {
				return nil, fmt.Errorf("resolve credential refresh journal: %w", errJournal)
			}
			ctx = codex.WithRefreshJournal(ctx, journal)
		} else if journal, okJournal := store.(codex.RefreshJournal); okJournal {
			ctx = codex.WithRefreshJournal(ctx, journal)
		}
	}
	if registrationEpoch != 0 && auth.RegistrationEpoch != registrationEpoch {
		if credentialVersion != 0 {
			return nil, errVerifyCredentialSuperseded
		}
		return nil, errors.New("auth registration changed before refresh")
	}
	if credentialVersion != 0 && auth.CredentialVersion != credentialVersion {
		return nil, errVerifyCredentialSuperseded
	}
	if credentialVersion != 0 && failedAccessToken != "" {
		m.markRejectedAccessToken(id, failedAccessToken)
	}
	if hasDisabledInvalidGrantFailure(auth) && !forceRefresh {
		return nil, errors.New("auth is disabled with invalid grant")
	}
	if hasClaudeAccountOnHoldDisabled(auth) && !forceRefresh {
		return nil, errors.New("auth is disabled due to account_on_hold")
	}
	if lazy, _ := ctx.Value(lazyCatalogRefreshKey{}).(bool); lazy {
		if m.antigravityRefreshPolicy(auth).mode != "lazy" || auth.Disabled || auth.Status == StatusDisabled || hasAntigravityTOSViolation(auth) || hasUnauthorizedAuthFailure(auth) || auth.RequiresSignIn || hasDisabledInvalidGrantFailure(auth) {
			return nil, errors.New("credential unavailable for lazy discovery")
		}
		if auth.HasValidAccessToken(time.Now()) {
			return auth, nil
		}
		if auth.NextRefreshAfter.After(time.Now()) {
			return nil, errors.New("credential refresh deferred")
		}
	}
	if isBackgroundRefreshContext(ctx) && !forceRefresh && m.skipLazyBackgroundRefresh(auth) {
		return nil, errors.New("antigravity background refresh disabled in lazy mode")
	}
	if isBackgroundRefreshContext(ctx) && m.shouldSkipAntigravityTOSRefresh(auth) && !forceRefresh {
		return nil, errors.New("auth refresh skipped due to antigravity tos_violation")
	}
	if hasUnauthorizedAuthFailure(auth) && !forceRefresh {
		return nil, errors.New("auth is unauthorized")
	}

	// Another request may already have refreshed this credential.
	if failedAccessToken != "" {
		if !authMatchesTokenPartition(auth, failedAccessToken) && (authAccessToken(auth) != "" || authOuterAccessToken(auth) != "") {
			return auth.Clone(), nil
		}
	}

	// Do not repeatedly submit an unchanged refresh grant already known to be terminally rejected.
	if !forceRefresh && authHasUnchangedRejectedRefreshToken(auth) {
		checkNow := time.Now()
		accessTokenRejected := failedAccessToken != "" && authMatchesTokenPartition(auth, failedAccessToken)
		if !accessTokenRejected && auth.HasValidAccessToken(checkNow) {
			shouldReschedule := false
			shouldUnschedule := false
			m.mu.Lock()
			if current := m.auths[id]; current != nil &&
				current.RegistrationEpoch == auth.RegistrationEpoch &&
				current.CredentialVersion == auth.CredentialVersion &&
				authHasUnchangedRejectedRefreshToken(current) {
				if exp, ok := current.AccessTokenExpirationTime(); ok && !exp.IsZero() && exp.After(checkNow) {
					if !current.NextRefreshAfter.Equal(exp) {
						current.NextRefreshAfter = exp
						shouldReschedule = true
					}
				} else if !current.NextRefreshAfter.IsZero() {
					current.NextRefreshAfter = time.Time{}
					shouldUnschedule = true
				}
				m.auths[id] = current
				if m.scheduler != nil {
					m.scheduler.upsertAuth(current.Clone())
				}
			}
			m.mu.Unlock()
			if shouldReschedule {
				m.queueRefreshReschedule(id)
			} else if shouldUnschedule {
				m.queueRefreshUnschedule(id)
			}
			if auth.RefreshError != nil {
				return nil, auth.RefreshError
			}
			if auth.LastError != nil {
				return nil, auth.LastError
			}
			return nil, errors.New("refresh token requires sign-in")
		}
		// Access token has expired (or was rejected by a 401) while refresh grant remains terminally rejected.
		shouldReschedule := false
		shouldUnschedule := false
		m.mu.Lock()
		if current := m.auths[id]; current != nil &&
			current.RegistrationEpoch == auth.RegistrationEpoch &&
			current.CredentialVersion == auth.CredentialVersion &&
			authHasUnchangedRejectedRefreshToken(current) {
			wasTerminalUnauthorized := hasUnauthorizedAuthFailure(current)
			current.Generation++
			current.UpdatedAt = checkNow
			current.Unavailable = true
			if current.Disabled || current.Status == StatusDisabled {
				current.Status = StatusDisabled
				if current.StatusMessage == "" {
					current.StatusMessage = "disabled"
				}
			} else {
				current.Status = StatusError
				current.StatusMessage = "unauthorized (refresh token invalid)"
			}
			current.NextRefreshAfter = time.Time{}
			current.NextRetryAfter = time.Time{}
			current.RefreshFailures = 0
			current.RequiresSignIn = true
			msg := "unauthorized (refresh token invalid)"
			if current.RefreshError != nil && strings.TrimSpace(current.RefreshError.Message) != "" {
				msg = current.RefreshError.Message
			}
			current.LastError = refreshAccessError(current, msg, accessTokenRejected, wasTerminalUnauthorized)
			if current.LastError.Code == "refresh_outcome_unknown" {
				current.StatusMessage = current.LastError.Message
				if current.Status != StatusDisabled {
					// Retain a positive recovery check delay for both job and on-demand paths.
					current.NextRefreshAfter = checkNow.Add(refreshCheckInterval)
					shouldReschedule = true
				} else {
					shouldUnschedule = true
				}
			} else {
				shouldUnschedule = true
			}
			m.auths[id] = current
			m.notifyAuthChangeLocked(id)
			if m.scheduler != nil {
				m.scheduler.upsertAuth(current.Clone())
			}
		}
		m.mu.Unlock()
		if shouldReschedule {
			m.queueRefreshReschedule(id)
		} else if shouldUnschedule {
			m.queueRefreshUnschedule(id)
		}
		if auth.RefreshError != nil {
			return nil, auth.RefreshError
		}
		return nil, &Error{Code: "unauthorized", Message: "unauthorized (refresh token invalid)", HTTPStatus: http.StatusUnauthorized}
	}

	// Honor recorded refresh backoff on non-forced Antigravity refreshes so
	// queued foreground callers do not immediately hammer OAuth again after 403/400 failures.
	if !forceRefresh {
		if errDeferred := antigravityDeferredRefreshError(auth, isJobPending, time.Now()); errDeferred != nil {
			return nil, errDeferred
		}
	}

	base := auth.Clone()
	if errOwnership := verifyAntigravityRequestCredential(ctx, base.Provider, base, false); errOwnership != nil {
		return nil, errOwnership
	}
	// Attach the Manager execution refresh coordinator so background probes spawned
	// inside Refresh can detach it and still serialize and persist follow-up refreshes.
	refreshCtx := m.withExecutionAuthRefresh(ctx, executionAuthRefreshOptions{holdRefreshLock: true})
	var updated *Auth
	var err error
	if plugin != nil {
		var handled bool
		updated, handled, err = plugin.RefreshAuth(refreshCtx, base.Clone())
		if err == nil && (!handled || updated == nil) {
			err = errors.New("plugin did not refresh credential")
		}
	} else {
		updated, err = exec.Refresh(refreshCtx, base.Clone())
	}
	// A background refresh has no request to replay. Its existing version
	// checks protect the store; only an in-flight request needs lineage proof.
	if err == nil && requestAttemptedAuthsFromContext(ctx) != nil {
		if errOwnership := verifyPreparedAntigravityCredential(ctx, base.Provider, base, updated); errOwnership != nil {
			return nil, errOwnership
		}
	}
	// Pure request/pool-scoped policy stops describe the request or client,
	// not a broken credential; return immediately without mutating credential state.
	if isPureRefreshRequestStopError(base.Provider, err) {
		return nil, wrapRequestStopError(err)
	}
	// Caller context expiration observed before sending an OAuth request
	// must not mark a healthy credential unavailable or set failure backoff.
	if preFlightErr, okPreFlight := unwrapPreFlightContextError(err); okPreFlight {
		return nil, preFlightErr
	}
	if credentialVersion != 0 && err != nil && ctx != nil && ctx.Err() != nil && !codex.IsRefreshOutcomeUnknown(err) {
		return nil, ctx.Err()
	}
	now := time.Now()
	isRefreshDeferred := errors.Is(err, baseauth.ErrRefreshDeferred) || errors.Is(err, codex.ErrSIWCRefreshDeferred)
	refreshCanceled := (errors.Is(err, context.Canceled) || isRefreshDeferred) && !codex.IsRefreshOutcomeUnknown(err)
	if refreshCanceled {
		var partitions interface {
			OuterRefreshError() error
			SIWCRefreshError() error
		}
		if errors.As(err, &partitions) {
			for _, partitionErr := range []error{partitions.OuterRefreshError(), partitions.SIWCRefreshError()} {
				if partitionErr != nil && !errors.Is(partitionErr, context.Canceled) && !errors.Is(partitionErr, baseauth.ErrRefreshDeferred) && !errors.Is(partitionErr, codex.ErrSIWCRefreshDeferred) {
					refreshCanceled = false
					break
				}
			}
		}
	}
	if refreshCanceled {
		backoff := time.Second
		if isRefreshDeferred {
			backoff = refreshCheckInterval
		}
		retryAfter := now.Add(backoff)
		var logDeferred bool
		var logDeferredExpired bool
		m.mu.Lock()
		if current := m.auths[id]; current != nil && current.RegistrationEpoch == base.RegistrationEpoch && current.CredentialVersion == base.CredentialVersion && !authDisallowsRefresh(current) {
			pendingJob := m.refreshJobs[id]
			isJobPending := pendingJob != nil && current.NextRefreshAfter.Equal(pendingJob.pendingUntil)
			if isJobPending || current.NextRefreshAfter.IsZero() || current.NextRefreshAfter.Before(retryAfter) {
				current.NextRefreshAfter = retryAfter
			}
			m.auths[id] = current
			if m.scheduler != nil {
				m.scheduler.upsertAuth(current.Clone())
			}
			if isRefreshDeferred {
				reasonKey := normalizeDeferredRefreshLogReason(err)
				expired := !current.HasValidAccessToken(now)
				if m.deferredRefreshLog == nil {
					m.deferredRefreshLog = make(map[string]deferredRefreshLogEntry)
				}
				prev, seen := m.deferredRefreshLog[id]
				if !seen ||
					prev.reason != reasonKey ||
					prev.expired != expired ||
					prev.registrationEpoch != current.RegistrationEpoch ||
					prev.credentialVersion != current.CredentialVersion {
					m.deferredRefreshLog[id] = deferredRefreshLogEntry{
						reason:            reasonKey,
						expired:           expired,
						registrationEpoch: current.RegistrationEpoch,
						credentialVersion: current.CredentialVersion,
					}
					logDeferred = true
					logDeferredExpired = expired
				}
			}
		}
		m.mu.Unlock()
		if isRefreshDeferred {
			if logDeferred {
				if logDeferredExpired {
					log.Warnf("refresh deferred for expired credential %s (%s): %v", auth.Provider, auth.ID, err)
				} else {
					log.Infof("refresh deferred for %s (%s): %v", auth.Provider, auth.ID, err)
				}
			} else {
				log.Debugf("refresh deferred for %s (%s): %v", auth.Provider, auth.ID, err)
			}
		} else {
			log.Debugf("refresh canceled for %s, %s", auth.Provider, auth.ID)
		}
		m.queueRefreshReschedule(id)
		return nil, err
	}
	if err == nil {
		probe := updated
		if probe == nil {
			probe = base.Clone()
		} else {
			probe = probe.Clone()
		}
		applyPreservedRenewalState(base, probe, updateModeRefresh, now)
		if !secretGrantChanged(base, probe) && authHasUnchangedRejectedRefreshToken(probe) {
			if probe.RefreshError != nil {
				err = probe.RefreshError
			} else if base != nil && base.LastError != nil {
				err = base.LastError
			} else {
				err = &Error{Code: "unauthorized", Message: "unauthorized (refresh token invalid)", HTTPStatus: http.StatusUnauthorized}
			}
		}
	}
	log.Debugf("refreshed %s, %s, %v", auth.Provider, auth.ID, err)
	if err != nil {
		return nil, m.recordRefreshFailure(ctx, id, base, failedAccessToken, credentialVersion, forceRefresh, now, err)
	}
	if updated == nil {
		updated = base.Clone()
	}
	// Preserve runtime created by the executor during Refresh.
	// If executor didn't set one, fall back to the previous runtime.
	if updated.Runtime == nil {
		updated.Runtime = auth.Runtime
	}
	updated.LastRefreshedAt = refreshedLastRefreshedAt(base, updated, now)
	updated.NextRefreshAfter = time.Time{}
	applyPreservedRenewalState(base, updated, updateModeRefresh, now)
	if authHasUnchangedRejectedRefreshToken(updated) {
		if exp, okExp := updated.AccessTokenExpirationTime(); okExp && !exp.IsZero() && exp.After(now) {
			updated.NextRefreshAfter = exp
		}
	}
	applyPreservedRejectedTokens(base, updated, true)
	canServeWithAccessToken := !updated.RequiresSignIn || updated.HasValidAccessToken(now)
	if canServeWithAccessToken && (updated.RejectedAccessToken == "" || authAccessToken(updated) != updated.RejectedAccessToken) {
		updated.RefreshFailures = 0
		cleared := reconcileAuthGrantCooldownAfterRefresh(updated, base, true, now)
		if !cleared && !updated.credentialRetryAfter.After(now) && !effectiveAuthForceUntil(updated).After(now) && !(updated.Quota.Exceeded && updated.Quota.NextRecoverAt.After(now)) {
			updated.LastError = nil
			updated.StatusMessage = ""
			updated.Unavailable = false
			if updated.Status == StatusError || updated.Status == "" {
				updated.Status = StatusActive
			}
		}
		_ = clearUnauthorizedModelStates(updated, now)
		if updated.credentialRetryAfter.After(now) || effectiveAuthForceUntil(updated).After(now) {
			updateAggregatedAvailability(updated, now)
		}
	} else if !canServeWithAccessToken && !updated.Disabled && updated.Status != StatusDisabled {
		updated.Unavailable = true
		updated.Status = StatusError
		if updated.StatusMessage == "" {
			updated.StatusMessage = "unauthorized (refresh token invalid)"
		}
		if updated.LastError == nil && updated.RefreshError != nil {
			updated.LastError = refreshAccessError(updated, updated.RefreshError.Message, failedAccessToken != "" && authMatchesTokenPartition(updated, failedAccessToken), hasUnauthorizedAuthFailure(base))
			if updated.LastError.Code == "refresh_outcome_unknown" {
				updated.StatusMessage = updated.LastError.Message
			}
		}
	}
	updated.UpdatedAt = now
	if m.shouldRefresh(updated, now) {
		updated.NextRefreshAfter = now.Add(refreshIneffectiveBackoff)
	}
	// A successful refresh may have rotated upstream tokens after cancellation.
	// Commit its result with context values intact; keep epoch checks and save ordering.
	commitCtx := context.WithoutCancel(ctx)
	if onPersistDone != nil {
		commitCtx = withAutoRefreshPersistDone(commitCtx, onPersistDone)
	}
	saved, committed, baseSuperseded, errUpdate := m.updateRefreshedAuthWithStatus(commitCtx, base, updated)
	if errUpdate != nil {
		// Warn, not debug: a restart after a lost persist fails with invalid_grant.
		log.WithFields(log.Fields{"auth_id": auth.ID, "credential": auth.ID, "provider": auth.Provider}).Warnf("persist refreshed auth %s (%s) failed: %v", auth.Provider, auth.ID, errUpdate)
		if credentialVersion != 0 && strings.Contains(errUpdate.Error(), "stale registration epoch") {
			return nil, errVerifyCredentialSuperseded
		}
		return nil, errUpdate
	}
	if saved == nil {
		if credentialVersion != 0 {
			return nil, errVerifyCredentialRemoved
		}
		return nil, fmt.Errorf("auth %s not found", id)
	}
	m.clearDeferredRefreshLog(id)
	if credentialVersion != 0 && (!committed || baseSuperseded) {
		return nil, errVerifyCredentialSuperseded
	}
	targetAuth := saved
	supportedModels, regEpoch := registry.GetGlobalRegistry().GetModelsAndEpochForClient(id)
	projections := make([]registry.ClientModelProjection, 0, len(supportedModels))
	for _, sm := range supportedModels {
		if sm == nil || strings.TrimSpace(sm.ID) == "" {
			continue
		}
		projections = append(projections, m.clientModelProjectionForAuth(targetAuth, sm.ID, now))
	}
	if targetAuth != nil && len(projections) > 0 {
		registry.GetGlobalRegistry().ApplyClientModelProjections(id, regEpoch, targetAuth.Generation, projections)
	}
	return saved.Clone(), nil
}

// persistRefreshedTOSViolation durably saves TOS deactivation and appeal
// metadata recorded during a failed refresh while respecting lock ordering.
func (m *Manager) persistRefreshedTOSViolation(ctx context.Context, id string, base *Auth) {
	if m == nil || id == "" {
		return
	}
	var adopted, adoptedCooldown bool
	defer func() {
		if adopted {
			m.RefreshSchedulerEntry(id)
			m.queueRefreshReschedule(id)
		}
		if adoptedCooldown {
			m.persistCooldownStates(context.Background())
		}
	}()
	releaseMutation := m.lockAuthMutation(id)
	defer releaseMutation()
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.auths[id]
	if current == nil {
		return
	}
	if base != nil && (current.RegistrationEpoch != base.RegistrationEpoch || current.CredentialVersion != base.CredentialVersion || secretGrantChanged(base, current)) {
		return
	}
	if !isTOSViolationResultError(current.LastError) {
		return
	}
	authID := current.ID
	provider := current.Provider
	var errPersist error
	adopted, adoptedCooldown, errPersist = m.persistLockedWithAdoption(WithCodexDiskOuterProtection(context.WithoutCancel(ctx)), current)
	if errPersist != nil {
		diag := internallogging.SafeDiagnosticForLog(errPersist.Error())
		if diag == "" {
			diag = internallogging.SafeErrorDiagnostic(errPersist)
		}
		// Ordinary persistence failures remain non-fatal, but never silent.
		log.WithFields(log.Fields{"auth_id": authID, "credential": authID, "provider": provider}).Warnf("failed to persist refreshed TOS violation for auth %s (%s): %s", provider, authID, diag)
	}
}

// persistRefreshedClaudeAccountOnHold durably saves Claude account_on_hold
// disablement recorded during a failed refresh while respecting lock ordering.
func (m *Manager) persistRefreshedClaudeAccountOnHold(ctx context.Context, id string, base *Auth) {
	if m == nil || id == "" {
		return
	}
	var adopted, adoptedCooldown bool
	defer func() {
		if adopted {
			m.RefreshSchedulerEntry(id)
			m.queueRefreshReschedule(id)
		}
		if adoptedCooldown {
			m.persistCooldownStates(context.Background())
		}
	}()
	releaseMutation := m.lockAuthMutation(id)
	defer releaseMutation()
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.auths[id]
	if current == nil {
		return
	}
	if base != nil && (current.RegistrationEpoch != base.RegistrationEpoch || current.CredentialVersion != base.CredentialVersion || secretGrantChanged(base, current)) {
		return
	}
	if !hasClaudeAccountOnHoldDisabled(current) {
		return
	}
	authID := current.ID
	provider := current.Provider
	var errPersist error
	adopted, adoptedCooldown, errPersist = m.persistLockedWithAdoption(WithCodexDiskOuterProtection(context.WithoutCancel(ctx)), current)
	if errPersist != nil {
		diag := internallogging.SafeDiagnosticForLog(errPersist.Error())
		if diag == "" {
			diag = internallogging.SafeErrorDiagnostic(errPersist)
		}
		log.WithFields(log.Fields{"auth_id": authID, "credential": authID, "provider": provider}).Warnf("failed to persist refreshed account_on_hold disablement for auth %s (%s): %s", provider, authID, diag)
	}
}

func antigravityDeferredRefreshError(auth *Auth, isJobPending bool, now time.Time) error {
	if auth == nil || isJobPending || !isAntigravityProvider(auth.Provider) {
		return nil
	}
	if !auth.NextRefreshAfter.After(now) {
		return nil
	}
	if auth.RefreshError == nil && auth.LastError == nil && !auth.RequiresSignIn {
		return nil
	}
	if auth.RefreshError != nil {
		return auth.RefreshError
	}
	if auth.LastError != nil {
		return auth.LastError
	}
	return errors.New("credential refresh deferred")
}

func unwrapPreFlightContextError(err error) (error, bool) {
	if err == nil {
		return nil, false
	}
	type preFlightContextErr interface {
		IsPreFlightContextError() bool
		Unwrap() error
	}
	var preFlight preFlightContextErr
	if errors.As(err, &preFlight) && preFlight != nil && preFlight.IsPreFlightContextError() {
		if cause := preFlight.Unwrap(); cause != nil {
			return cause, true
		}
		return err, true
	}
	return nil, false
}

func isPureRefreshRequestStopError(provider string, err error) bool {
	if err == nil {
		return false
	}
	if isRequestStopError(err) && !isCredentialScopedError(err) {
		return true
	}
	return classifyAntigravityPolicyStopForProvider(provider, err) == antigravityPolicyStopRequestOnly
}

func (m *Manager) recordRefreshFailure(ctx context.Context, id string, base *Auth, failedAccessToken string, credentialVersion uint64, forceRefresh bool, now time.Time, err error) error {
	if m == nil || base == nil || err == nil {
		return err
	}
	var decision RefreshFailureDecision
	var disabledSnapshot *Auth
	var schedulerSnapshot *Auth
	m.mu.Lock()
	if current := m.auths[id]; current != nil {
		if current.RegistrationEpoch != base.RegistrationEpoch || current.CredentialVersion != base.CredentialVersion || secretGrantChanged(base, current) || authDisallowsRefresh(current) {
			m.mu.Unlock()
			if credentialVersion != 0 {
				return errVerifyCredentialSuperseded
			}
			return err
		}
		if m.deferredRefreshLog != nil {
			delete(m.deferredRefreshLog, id)
		}
		generation := current.Generation
		decision = ApplyCredentialRefreshFailure(current, err, now, RefreshFailureOptions{
			RejectedAccessToken: failedAccessToken, Force: forceRefresh, SkipAntigravityTOS: m.skipAntigravityTOSRefresh(),
		})
		if decision.notify {
			m.notifyAuthChangeLocked(id)
		}
		if decision.disabled {
			disabledSnapshot = current.Clone()
		}
		if m.scheduler != nil && generation != current.Generation {
			schedulerSnapshot = current.Clone()
		}
	}
	m.mu.Unlock()
	if decision.warning != "" {
		log.Warnf("credential refresh failed for %s (%s): %s; %s", base.Provider, id, decision.warningMessage, decision.warning)
	}
	if m.scheduler != nil && schedulerSnapshot != nil {
		m.scheduler.upsertAuth(schedulerSnapshot)
	}
	if decision.tosViolation {
		m.persistRefreshedTOSViolation(ctx, id, base)
	} else if decision.accountOnHold {
		m.persistRefreshedClaudeAccountOnHold(ctx, id, base)
	}
	if disabledSnapshot != nil {
		m.forgetWeightedAuthUpTo(disabledSnapshot.ID, disabledSnapshot.RegistrationEpoch, disabledSnapshot.Generation)
		m.invalidateDisabledSessionAffinity(disabledSnapshot)
		m.applyDisabledModelProjections(disabledSnapshot, now)
	}
	if decision.Reschedule {
		m.queueRefreshReschedule(id)
	} else if decision.Unschedule {
		m.queueRefreshUnschedule(id)
	}
	return err
}

// RefreshFailureOptions describes the failed request independently of the host's storage.
type RefreshFailureOptions struct {
	RejectedAccessToken  string
	ActiveAccessRejected bool
	Force                bool
	SkipAntigravityTOS   bool
}

// RefreshFailureDecision describes scheduling and access after a failed acquisition.
// RetainAccess does not override independent quota, model or operator restrictions.
type RefreshFailureDecision struct {
	Terminal, RetainAccess                        bool
	Reschedule, Unschedule                        bool
	notify, disabled, tosViolation, accountOnHold bool
	warning, warningMessage                       string
}

// ApplyCredentialRefreshFailure updates an authoritative credential in place.
// Callers handle concurrency checks, notifications, logging and persistence.
func ApplyCredentialRefreshFailure(current *Auth, err error, now time.Time, opts RefreshFailureOptions) (decision RefreshFailureDecision) {
	if current == nil || err == nil {
		return decision
	}
	if opts.ActiveAccessRejected && opts.RejectedAccessToken == "" {
		opts.RejectedAccessToken = authAccessToken(current)
	}
	unauthorized := isUnauthorizedError(err)
	invalidGrant := isInvalidGrantError(err)
	if strings.EqualFold(strings.TrimSpace(current.Provider), "antigravity") {
		unauthorized = statusCodeFromError(err) == http.StatusUnauthorized
		invalidGrant = invalidGrant && isTerminalRefreshError(current, err)
	}
	decision.accountOnHold = isClaudeAccountOnHoldRefreshError(current, err)
	decision.Terminal = isTerminalRefreshError(current, err)
	sanitizedRefreshErr := sanitizeRenewalError(current, err)
	decision.warningMessage = sanitizedRefreshErr.Message
	tosViolationUnauth := isTOSViolationResultError(sanitizedRefreshErr)
	wasTerminalUnauthorized := hasUnauthorizedAuthFailure(current)
	if wasTerminalUnauthorized && !opts.Force && !tosViolationUnauth && !decision.accountOnHold {
		if opts.RejectedAccessToken != "" && recordRejectedTokenOnAuth(current, opts.RejectedAccessToken) {
			current.Generation++
			current.UpdatedAt = now
			decision.notify = true
		}
		return decision
	}
	if opts.RejectedAccessToken != "" {
		recordRejectedTokenOnAuth(current, opts.RejectedAccessToken)
	}
	if wasTerminalUnauthorized {
		current.Generation++
		current.UpdatedAt = now
		current.Unavailable = true
		current.Status = StatusError
		current.NextRefreshAfter = time.Time{}
		current.NextRetryAfter = time.Time{}
		current.RefreshError = sanitizedRefreshErr
		if tosViolationUnauth {
			current.StatusMessage = "tos_violation"
			current.Status = StatusDisabled
			current.Disabled = true
			current.RefreshFailures = 0
			current.RequiresSignIn = false
			current.RenewalVerified = false
			current.LastRenewalVerifiedAt = time.Time{}
			current.RejectedRefreshToken = ""
			current.RejectedSIWCRefreshToken = ""
			current.LastError = cloneError(sanitizedRefreshErr)
			persistTOSViolationMetadata(current, sanitizedRefreshErr)
			if opts.SkipAntigravityTOS && hasAntigravityTOSViolation(current) {
				current.NextRefreshAfter = time.Time{}
				decision.Unschedule = true
			} else {
				current.NextRefreshAfter = now.Add(refreshFailureBackoff)
				decision.Reschedule = true
			}
			decision.disabled = true
		} else if decision.accountOnHold {
			current.StatusMessage = claudeAccountOnHoldCode
			current.Status = StatusDisabled
			current.Disabled = true
			current.RefreshFailures = 0
			current.RequiresSignIn = false
			current.RenewalVerified = false
			current.LastRenewalVerifiedAt = time.Time{}
			current.RejectedRefreshToken = ""
			current.RejectedSIWCRefreshToken = ""
			current.LastError = cloneError(sanitizedRefreshErr)
			persistClaudeAccountOnHoldMetadata(current)
			decision.Unschedule = true
			decision.disabled = true
		} else {
			if decision.Terminal || invalidGrant {
				current.RequiresSignIn = true
				recordRejectedRefreshTokens(current, err)
				if current.RenewalEventAt.IsZero() {
					current.RenewalEventAt = now
				}
				current.LastError = &Error{Code: "unauthorized", Message: sanitizedRefreshErr.Message, HTTPStatus: http.StatusUnauthorized}
				current.StatusMessage = "unauthorized (refresh token invalid)"
			}
			decision.Unschedule = true
		}
		decision.tosViolation = tosViolationUnauth
		decision.notify = true
		return decision
	}
	current.Generation++
	current.UpdatedAt = now
	current.LastError = refreshErrorFromError(err)
	decision.tosViolation = isTOSViolationResultError(current.LastError) || isTOSViolationResultError(sanitizedRefreshErr)
	if decision.tosViolation {
		if isTOSViolationResultError(sanitizedRefreshErr) {
			current.RefreshError = sanitizedRefreshErr
			current.LastError = cloneError(sanitizedRefreshErr)
		} else {
			current.RefreshError = cloneError(current.LastError)
		}
		current.RequiresSignIn = false
		current.RenewalVerified = false
		current.LastRenewalVerifiedAt = time.Time{}
		current.RejectedRefreshToken = ""
		current.RejectedSIWCRefreshToken = ""
	} else if decision.accountOnHold {
		current.RefreshError = sanitizedRefreshErr
		current.LastError = cloneError(sanitizedRefreshErr)
		current.RequiresSignIn = false
		current.RenewalVerified = false
		current.LastRenewalVerifiedAt = time.Time{}
		current.RejectedRefreshToken = ""
		current.RejectedSIWCRefreshToken = ""
	} else if decision.Terminal {
		current.RefreshError = sanitizedRefreshErr
		current.RequiresSignIn = true
		current.RenewalVerified = false
		current.LastRenewalVerifiedAt = time.Time{}
		recordRejectedRefreshTokens(current, err)
		if current.RenewalEventAt.IsZero() {
			current.RenewalEventAt = now
		}
	} else if authHasAnyRejectedRefreshPartition(current) {
		// Preserve existing terminal sign-in requirement from the other partition
		// when a healthy partition encounters a transient refresh failure.
		current.RequiresSignIn = true
		if current.RefreshError == nil || !isTerminalRefreshError(current, current.RefreshError) {
			current.RefreshError = sanitizedRefreshErr
		}
	} else {
		current.RefreshError = sanitizedRefreshErr
		current.RequiresSignIn = false
	}

	isDisabled := current.Disabled || current.Status == StatusDisabled
	hasValidAccessToken := current.HasValidAccessToken(now)
	// opts.RejectedAccessToken is set only when upstream rejected this exact access
	// token. Its expiry time no longer proves it is usable.
	accessTokenRejected := opts.RejectedAccessToken != "" && authMatchesTokenPartition(current, opts.RejectedAccessToken)
	if decision.tosViolation {
		current.StatusMessage = "tos_violation"
		current.Status = StatusDisabled
		current.Disabled = true
		current.Unavailable = true
		current.NextRetryAfter = time.Time{}
		current.RefreshFailures = 0
		persistTOSViolationMetadata(current, current.LastError)
		if opts.SkipAntigravityTOS && hasAntigravityTOSViolation(current) {
			current.NextRefreshAfter = time.Time{}
			decision.Unschedule = true
		} else {
			current.NextRefreshAfter = now.Add(refreshFailureBackoff)
			decision.Reschedule = true
		}
		decision.disabled = true
	} else if decision.accountOnHold {
		current.StatusMessage = claudeAccountOnHoldCode
		current.Status = StatusDisabled
		current.Disabled = true
		current.Unavailable = true
		current.NextRefreshAfter = time.Time{}
		current.NextRetryAfter = time.Time{}
		current.RefreshFailures = 0
		persistClaudeAccountOnHoldMetadata(current)
		decision.Unschedule = true
		decision.disabled = true
		decision.warning = "disabling restricted credential"
	} else if isDisabled && invalidGrant {
		current.Unavailable = true
		current.Status = StatusDisabled
		current.NextRefreshAfter = time.Time{}
		current.RefreshFailures = 0
		current.StatusMessage = "disabled (invalid grant)"
		decision.Unschedule = true
	} else if isDisabled && decision.Terminal {
		current.Unavailable = true
		current.Status = StatusDisabled
		current.RefreshFailures = 0
		if current.StatusMessage == "" {
			current.StatusMessage = "disabled"
		}
		if !authHasUnchangedRejectedRefreshToken(current) {
			current.NextRefreshAfter = now.Add(refreshFailureBackoff)
			decision.Reschedule = true
		} else if hasValidAccessToken && !accessTokenRejected {
			if exp, ok := current.AccessTokenExpirationTime(); ok && !exp.IsZero() && exp.After(now) {
				current.NextRefreshAfter = exp
				decision.Reschedule = true
			} else {
				current.NextRefreshAfter = time.Time{}
				decision.Unschedule = true
			}
		} else {
			current.NextRefreshAfter = time.Time{}
			decision.Unschedule = true
		}
	} else if isDisabled {
		current.Unavailable = true
		current.Status = StatusDisabled
		current.NextRefreshAfter = now.Add(refreshFailureBackoff)
		if current.StatusMessage == "" {
			current.StatusMessage = "disabled"
		}
		decision.Reschedule = true
	} else if accessTokenRejected && (invalidGrant || decision.Terminal) {
		// Neither token can recover without a new login. Stop selecting the
		// credential until its tokens change instead of retrying it after
		// every cooldown and returning the same 401 to clients.
		current.Unavailable = true
		current.Status = StatusError
		current.NextRefreshAfter = time.Time{}
		current.NextRetryAfter = time.Time{}
		current.RefreshFailures = 0
		current.LastError = &Error{Code: "unauthorized", Message: sanitizedRefreshErr.Message, HTTPStatus: http.StatusUnauthorized}
		if unauthorized && !invalidGrant {
			current.StatusMessage = "unauthorized"
		} else {
			current.StatusMessage = "unauthorized (refresh token invalid)"
		}
		decision.Unschedule = true
	} else if !hasValidAccessToken || accessTokenRejected {
		current.Unavailable = true
		current.Status = StatusError
		if unauthorized || decision.Terminal {
			current.NextRefreshAfter = time.Time{}
			current.NextRetryAfter = time.Time{}
			current.RefreshFailures = 0
			current.LastError = refreshAccessError(current, sanitizedRefreshErr.Message, accessTokenRejected, wasTerminalUnauthorized)
			if current.LastError.Code == "refresh_outcome_unknown" {
				current.StatusMessage = current.LastError.Message
				if current.Status != StatusDisabled {
					current.NextRefreshAfter = now.Add(refreshCheckInterval)
					decision.Reschedule = true
				} else {
					decision.Unschedule = true
				}
			} else {
				if unauthorized {
					current.StatusMessage = "unauthorized"
				} else {
					current.StatusMessage = "unauthorized (refresh token invalid)"
				}
				decision.Unschedule = true
			}
		} else if invalidGrant {
			current.RefreshFailures++
			current.NextRefreshAfter = now.Add(invalidGrantBackoffDuration(current.RefreshFailures))
			current.StatusMessage = "invalid grant (retrying)"
			decision.Reschedule = true
		} else {
			current.RefreshFailures = 0
			current.NextRefreshAfter = now.Add(refreshFailureBackoff)
			current.StatusMessage = "token expired"
			decision.Reschedule = true
		}
	} else if decision.Terminal {
		decision.RetainAccess = true
		// Access token remains valid, but refresh grant was terminally rejected.
		// Preserve working inference and defer refresh check until access_token expiry
		// when no other healthy refresh partition remains.
		current.RefreshFailures = 0
		if !authHasUnchangedRejectedRefreshToken(current) {
			current.NextRefreshAfter = time.Time{}
			decision.Reschedule = true
		} else if exp, ok := current.AccessTokenExpirationTime(); ok && !exp.IsZero() && exp.After(now) {
			current.NextRefreshAfter = exp
			decision.Reschedule = true
		} else {
			current.NextRefreshAfter = time.Time{}
			decision.Unschedule = true
		}
		warnKey := current.RejectedRefreshToken + "|" + current.RejectedSIWCRefreshToken
		if warnKey == "|" {
			warnKey = "terminal"
		}
		if !current.Unavailable && current.RenewalWarnedRefreshToken != warnKey {
			current.RenewalWarnedRefreshToken = warnKey
			decision.warning = "retaining active credential as access token is unexpired"
		}
	} else {
		decision.RetainAccess = true
		// Access token remains valid. Preserve current in-flight/cooldown status without overwrite.
		nextRetry := now.Add(refreshFailureBackoff)
		if invalidGrant {
			current.RefreshFailures++
			nextRetry = now.Add(invalidGrantBackoffDuration(current.RefreshFailures))
		} else {
			current.RefreshFailures = 0
		}
		if exp, ok := current.AccessTokenExpirationTime(); ok && !exp.IsZero() && nextRetry.After(exp) {
			nextRetry = exp
		}
		current.NextRefreshAfter = nextRetry
		decision.Reschedule = true

		if !current.Unavailable {
			decision.warning = "retaining active credential as access token is unexpired"
		}
	}
	if decision.Reschedule && !decision.Terminal && !decision.tosViolation && !decision.accountOnHold {
		if retryAfter := retryAfterFromError(err); retryAfter != nil && *retryAfter > 0 {
			if retryAt := now.Add(*retryAfter); retryAt.After(current.NextRefreshAfter) {
				current.NextRefreshAfter = retryAt
			}
		}
	}
	decision.notify = decision.Unschedule || decision.tosViolation || decision.accountOnHold || hasUnauthorizedAuthFailure(current) ||
		(current.LastError != nil && current.LastError.Code == "refresh_outcome_unknown" && current.Unavailable)
	return decision
}

func isDisabledSnapshotStillCurrentLocked(current, snapshot *Auth) bool {
	return current != nil &&
		snapshot != nil &&
		current.RegistrationEpoch == snapshot.RegistrationEpoch &&
		current.CredentialVersion == snapshot.CredentialVersion &&
		(hasClaudeAccountOnHoldDisabled(current) ||
			((current.Disabled || current.Status == StatusDisabled) &&
				(hasAntigravityTOSViolation(current) || isTOSViolationResultError(current.LastError))))
}

func (m *Manager) invalidateDisabledSessionAffinity(snapshot *Auth) {
	if m == nil || snapshot == nil || snapshot.ID == "" {
		return
	}
	releaseMutation := m.lockAuthMutation(snapshot.ID)
	defer releaseMutation()

	m.mu.RLock()
	current := m.auths[snapshot.ID]
	stillCurrent := isDisabledSnapshotStillCurrentLocked(current, snapshot)
	sel := m.selector
	m.mu.RUnlock()
	if !stillCurrent || sel == nil {
		return
	}
	if affinity, okAffinity := sel.(*SessionAffinitySelector); okAffinity && affinity != nil {
		if released, protectedModels := affinity.invalidateDisabledAuthWithProtectedModels(snapshot.ID); released {
			m.releasePluginSessionBindingsForAuth(snapshot.ID, protectedModels...)
		}
		return
	}
	if invalidator, ok := sel.(interface{ InvalidateDisabledAuth(string) }); ok && invalidator != nil {
		invalidator.InvalidateDisabledAuth(snapshot.ID)
	}
}

func (m *Manager) applyDisabledModelProjections(snapshot *Auth, now time.Time) {
	if m == nil || snapshot == nil || snapshot.ID == "" {
		return
	}
	releaseMutation := m.lockAuthMutation(snapshot.ID)
	defer releaseMutation()

	m.mu.RLock()
	current := m.auths[snapshot.ID]
	stillCurrent := isDisabledSnapshotStillCurrentLocked(current, snapshot)
	if stillCurrent {
		snapshot = current.Clone()
	}
	m.mu.RUnlock()
	if !stillCurrent {
		return
	}

	supportedModels, regEpoch := registry.GetGlobalRegistry().GetModelsAndEpochForClient(snapshot.ID)
	if len(supportedModels) == 0 {
		return
	}
	projections := make([]registry.ClientModelProjection, 0, len(supportedModels))
	for _, sm := range supportedModels {
		if sm == nil || strings.TrimSpace(sm.ID) == "" {
			continue
		}
		projections = append(projections, m.clientModelProjectionForAuth(snapshot, sm.ID, now))
	}
	if len(projections) > 0 {
		registry.GetGlobalRegistry().ApplyClientModelProjections(snapshot.ID, regEpoch, snapshot.Generation, projections)
	}
}

// ForceRefreshAuth triggers an immediate synchronous refresh for the credential.
func (m *Manager) ForceRefreshAuth(ctx context.Context, id string) (*Auth, error) {
	if m == nil {
		return nil, errors.New("auth manager is nil")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, errors.New("auth id is empty")
	}
	return m.refreshAuthForRequest(withForceRefresh(ctx), id, "")
}

func (m *Manager) refreshWorkers() int {
	workers := refreshMaxConcurrency
	if m != nil {
		if cfg, ok := m.runtimeConfig.Load().(*internalconfig.Config); ok && cfg != nil && cfg.AuthAutoRefreshWorkers > 0 {
			workers = cfg.AuthAutoRefreshWorkers
		}
	}
	return workers
}

// ForceRefreshResult records the outcome of a forced refresh for one credential.
type ForceRefreshResult struct {
	ID      string `json:"id"`
	Success bool   `json:"success"`
	Error   string `json:"error,omitempty"`
}

// ForceRefreshAll triggers an immediate refresh for all credentials that have refresh tokens or custom refresh evaluators.
func (m *Manager) ForceRefreshAll(ctx context.Context) []ForceRefreshResult {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.RLock()
	ids := make([]string, 0, len(m.auths))
	for id, auth := range m.auths {
		if auth == nil || auth.Disabled || auth.Status == StatusDisabled || m.shouldSkipAntigravityBulkRefresh(auth) {
			continue
		}
		plugin, supported := m.refreshRoute(auth, time.Now())
		if supported && (plugin != nil || authHasRefreshCredential(auth) || auth.Runtime != nil) {
			ids = append(ids, id)
		}
	}
	m.mu.RUnlock()

	results := make([]ForceRefreshResult, len(ids))
	if len(ids) == 0 {
		return results
	}

	workers := m.refreshWorkers()
	if workers <= 0 {
		workers = 1
	}
	if workers > len(ids) {
		workers = len(ids)
	}

	type refreshJob struct {
		index  int
		authID string
	}

	jobCh := make(chan refreshJob, len(ids))
	for i, id := range ids {
		jobCh <- refreshJob{index: i, authID: id}
	}
	close(jobCh)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobCh {
				if errCtx := ctx.Err(); errCtx != nil {
					results[job.index] = ForceRefreshResult{
						ID:      job.authID,
						Success: false,
						Error:   errCtx.Error(),
					}
					continue
				}

				_, err := m.ForceRefreshAuth(context.WithValue(ctx, bulkForceRefreshContextKey{}, true), job.authID)
				res := ForceRefreshResult{ID: job.authID, Success: err == nil}
				if err != nil {
					res.Error = err.Error()
				}
				results[job.index] = res
			}
		}()
	}
	wg.Wait()
	return results
}

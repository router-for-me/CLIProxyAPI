package auth

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type antigravityModelStateContextKey struct{}

type antigravityAttemptedModelsContextKey struct{}

type antigravityAttemptedModels struct {
	mu     sync.Mutex
	models map[string]string
}

func withAntigravityAttemptedModels(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(antigravityAttemptedModelsContextKey{}).(*antigravityAttemptedModels); ok {
		return ctx
	}
	return context.WithValue(ctx, antigravityAttemptedModelsContextKey{}, &antigravityAttemptedModels{})
}

func recordAntigravityAttemptedModel(ctx context.Context, authID, model string) {
	if ctx == nil || authID == "" {
		return
	}
	modelKey := canonicalModelKey(model)
	if modelKey == "" {
		return
	}
	tracker, ok := ctx.Value(antigravityAttemptedModelsContextKey{}).(*antigravityAttemptedModels)
	if !ok || tracker == nil {
		return
	}
	tracker.mu.Lock()
	if tracker.models == nil {
		tracker.models = make(map[string]string)
	}
	tracker.models[authID] = modelKey
	tracker.mu.Unlock()
}

func antigravityAttemptedModelForAuth(ctx context.Context, authID string) string {
	if ctx == nil || authID == "" {
		return ""
	}
	tracker, ok := ctx.Value(antigravityAttemptedModelsContextKey{}).(*antigravityAttemptedModels)
	if !ok || tracker == nil {
		return ""
	}
	tracker.mu.Lock()
	model := tracker.models[authID]
	tracker.mu.Unlock()
	return model
}

func recordAntigravityAttemptedModelFromAttempt(ctx, attemptCtx context.Context, provider, authID, fallbackModel string, err error) {
	if !strings.EqualFold(strings.TrimSpace(provider), "antigravity") || authID == "" {
		return
	}
	if model := antigravityResultModel(attemptCtx, Result{Provider: "antigravity"}); model != "" {
		recordAntigravityAttemptedModel(ctx, authID, model)
		return
	}
	if err != nil {
		if _, rejected := errors.AsType[antigravityTargetRejectedError](err); rejected {
			var cooldownErr *modelCooldownError
			if errors.As(err, &cooldownErr) && cooldownErr != nil && cooldownErr.model != "" {
				recordAntigravityAttemptedModel(ctx, authID, cooldownErr.model)
			}
			return
		}
	}
	if fallbackModel != "" {
		recordAntigravityAttemptedModel(ctx, authID, fallbackModel)
	}
}

func (m *Manager) withAntigravityModelState(ctx context.Context, auth *Auth) context.Context {
	if auth == nil || auth.Provider != "antigravity" || !m.localExecutionAllowed() {
		return ctx
	}
	return context.WithValue(ctx, antigravityModelStateContextKey{}, m)
}

// CheckAntigravityTargetModel checks model-level admission for a late variant
// without reinterpreting credential-level admission or reopening the catalog.
func CheckAntigravityTargetModel(ctx context.Context, auth *Auth, model string, now time.Time, useCredits bool) error {
	return checkAntigravityModelAdmission(ctx, auth, model, now, useCredits, false)
}

// CheckAntigravityDirectCreditsModel checks model-level admission for a direct
// Antigravity model during credits fallback without reinterpreting credential-level
// admission or reopening the catalog.
func CheckAntigravityDirectCreditsModel(ctx context.Context, auth *Auth, model string, now time.Time) error {
	return checkAntigravityModelAdmission(ctx, auth, model, now, true, true)
}

func checkAntigravityModelAdmission(ctx context.Context, auth *Auth, model string, now time.Time, useCredits, directCredits bool) error {
	if ctx != nil && auth != nil {
		if m, ok := ctx.Value(antigravityModelStateContextKey{}).(*Manager); ok {
			m.mu.RLock()
			defer m.mu.RUnlock()
			// The source model's scheduler shard may have an older copy of the
			// target state. Use the live state only for the same credential.
			if current := m.auths[auth.ID]; current != nil &&
				current.RegistrationEpoch == auth.RegistrationEpoch &&
				strings.EqualFold(strings.TrimSpace(current.Provider), strings.TrimSpace(auth.Provider)) &&
				(current.CredentialVersion == auth.CredentialVersion || sameAntigravityRequestCredential(auth, current, false)) {
				auth = current
			}
		}
	}
	if state := existingModelState(auth, model); state != nil {
		blocked, _, next := availabilityBlock(state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now)
		if state.Status == StatusDisabled || (blocked && next.IsZero()) {
			recordAntigravityAttemptedModel(ctx, auth.ID, model)
			return &Error{Message: "selected Antigravity model is unavailable", HTTPStatus: http.StatusServiceUnavailable}
		}
		if directCredits {
			if !antigravityCreditsAllowsModelState(auth, state, now) {
				recordAntigravityAttemptedModel(ctx, auth.ID, model)
				deadline := next
				if forceUntil := effectiveModelForceUntil(state); forceUntil.After(deadline) {
					deadline = forceUntil
				}
				if state.nonCapacityCooldownUntil.After(deadline) {
					deadline = state.nonCapacityCooldownUntil
				}
				if state.nonQuotaCooldownUntil.After(deadline) {
					deadline = state.nonQuotaCooldownUntil
				}
				if deadline.After(now) {
					return &trustedRetryAfterError{cause: newModelCooldownError(model, "antigravity", deadline.Sub(now)), deadline: deadline}
				}
				return &Error{Message: "selected Antigravity model is unavailable", HTTPStatus: http.StatusServiceUnavailable}
			}
			return nil
		}
		if blocked && !(useCredits && antigravityCreditsAllowsTargetQuota(auth, state, now)) {
			recordAntigravityAttemptedModel(ctx, auth.ID, model)
			return &trustedRetryAfterError{cause: newModelCooldownError(model, "antigravity", next.Sub(now)), deadline: next}
		}
	}
	return nil
}

func antigravityCreditsRetryHintFromError(stateErr *Error) *time.Duration {
	if stateErr == nil || stateErr.Metadata == nil {
		return nil
	}
	hint := stateErr.Metadata[antigravityCreditsRetryHintKey]
	if hint == "" {
		return nil
	}
	if nanos, errParse := strconv.ParseInt(hint, 10, 64); errParse == nil {
		delay := time.Duration(nanos)
		return &delay
	}
	return nil
}

func isNonForcedAntigravityCapacity503ResultError(err *Error) bool {
	return err != nil &&
		!isForceCooldownError(err) &&
		statusCodeFromResult(err) == http.StatusServiceUnavailable &&
		isAntigravityCreditsCapacity503(err)
}

func isActiveCapacity503ModelState(state *ModelState, now time.Time) bool {
	if state == nil {
		return false
	}
	if isNonForcedAntigravityCapacity503ResultError(state.LastError) {
		return true
	}
	// When a refresh strips an overlaying 401 error, LastError becomes nil while
	// nonAuthNonQuotaCooldownUntil > now with zero/expired non-capacity deadlines
	// uniquely identifies a surviving non-forced Antigravity capacity 503.
	return state.LastError == nil &&
		state.nonAuthNonQuotaCooldownUntil.After(now) &&
		!state.nonAuthNonCapacityCooldownUntil.After(now) &&
		!state.nonCapacityCooldownUntil.After(now)
}

// hasActiveAntigravityCredentialLockout reports whether auth is subject to a
// credential-wide lockout (disabled, sign-in required, unauthorized failure,
// credential retry/forced cooldown, credential_quota, active 402, or permanent
// auth unavailability) that credits fallback must never bypass even when the
// target model has no per-model state.
func hasActiveAntigravityCredentialLockout(auth *Auth, now time.Time) bool {
	if auth == nil || auth.Disabled || auth.Status == StatusDisabled || auth.RequiresSignIn ||
		hasUnauthorizedAuthFailure(auth) || auth.credentialRetryAfter.After(now) || auth.nonAuthCredentialRetryAfter.After(now) {
		return true
	}
	if effectiveAuthForceUntil(auth).After(now) {
		return true
	}
	if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
		return true
	}
	if statusCodeFromResult(auth.LastError) == http.StatusPaymentRequired && (auth.Unavailable || auth.NextRetryAfter.After(now)) {
		return true
	}
	if auth.Unavailable && !auth.Quota.Exceeded && auth.NextRetryAfter.IsZero() {
		return true
	}
	return false
}

// antigravityCreditsAllowsModelState reports whether a direct Antigravity
// model's per-model state is eligible for credits fallback. It rejects
// disabled models, permanent unavailability, active forced cooldowns, and
// non-quota cooldowns other than non-forced 503 capacity exhaustion.
func antigravityCreditsAllowsModelState(auth *Auth, state *ModelState, now time.Time) bool {
	if state == nil {
		return true
	}
	if state.Status == StatusDisabled || effectiveModelForceUntil(state).After(now) || state.nonCapacityCooldownUntil.After(now) {
		return false
	}
	isCapacity503 := isActiveCapacity503ModelState(state, now)
	if state.nonQuotaCooldownUntil.After(now) && !isCapacity503 {
		return false
	}
	blocked, _, next := availabilityBlock(state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now)
	if !blocked {
		return true
	}
	if next.IsZero() {
		return false
	}
	if hasActiveAntigravityCredentialLockout(auth, now) ||
		(statusCodeFromResult(state.LastError) == http.StatusPaymentRequired && (state.Unavailable || state.NextRetryAfter.After(now))) {
		return false
	}
	if state.Quota.Exceeded && state.Quota.NextRecoverAt.After(now) {
		if (state.Quota.Reason != "" && state.Quota.Reason != "quota") ||
			state.NextRetryAfter.After(state.Quota.NextRecoverAt) ||
			state.nonQuotaCooldownUntil.After(now) {
			return false
		}
		if state.LastError == nil {
			return true
		}
		if !isQuotaCooldownResultError(state.LastError) {
			return false
		}
		return isAntigravityCreditsQuota429(state.LastError, antigravityCreditsRetryHintFromError(state.LastError))
	}
	return isCapacity503
}

func antigravityCreditsAllowsSwitchedModelState(auth *Auth, state *ModelState, now time.Time) bool {
	if state == nil {
		return true
	}
	if state.Status == StatusDisabled || effectiveModelForceUntil(state).After(now) || state.nonCapacityCooldownUntil.After(now) {
		return false
	}
	isCapacity503 := isActiveCapacity503ModelState(state, now)
	if state.nonQuotaCooldownUntil.After(now) && !isCapacity503 {
		return false
	}
	blocked, _, next := availabilityBlock(state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now)
	if blocked && next.IsZero() {
		return false
	}
	if blocked && !antigravityCreditsAllowsTargetQuota(auth, state, now) {
		return false
	}
	return true
}

func antigravityCreditsAllowsCandidateModel(ctx context.Context, auth *Auth, routeModel, targetModel string, opts cliproxyexecutor.Options, cfg *internalconfig.Config, now time.Time) bool {
	if hasActiveAntigravityCredentialLockout(auth, now) {
		return false
	}
	if observedModel := antigravityAttemptedModelForAuth(ctx, auth.ID); observedModel != "" {
		if !sameCanonicalModelKey(observedModel, targetModel) {
			return antigravityCreditsAllowsSwitchedModelState(auth, existingModelState(auth, observedModel), now)
		}
		return antigravityCreditsAllowsModelState(auth, existingModelState(auth, targetModel), now)
	}
	if opts.RequestAfterAuthInterceptor != nil && antigravityModelHasThinkingGroup(ctx, auth, targetModel) {
		// An after-auth interceptor may rewrite the thinking effort and select a
		// different late variant; defer model-level admission to the executor.
		return true
	}
	if requestedModel := antigravityRequestedTargetModel(ctx, auth, routeModel, targetModel, opts, cfg); requestedModel != "" {
		return antigravityCreditsAllowsSwitchedModelState(auth, existingModelState(auth, requestedModel), now)
	}
	if len(opts.OriginalRequest) == 0 && antigravityModelHasThinkingGroup(ctx, auth, targetModel) {
		// Without a request payload to determine whether a grouped model will
		// switch variants, do not reject the credential based on the source model.
		return true
	}
	return antigravityCreditsAllowsModelState(auth, existingModelState(auth, targetModel), now)
}

func antigravityCreditsStateHasActiveBypassableCooldown(auth *Auth, state *ModelState, switched bool, now time.Time) bool {
	if state == nil {
		return false
	}
	blocked, _, next := availabilityBlock(state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now)
	if !blocked || next.IsZero() {
		return false
	}
	if switched {
		return antigravityCreditsAllowsSwitchedModelState(auth, state, now)
	}
	return antigravityCreditsAllowsModelState(auth, state, now)
}

// antigravityCreditsHasActiveBypassableCooldown reports whether auth already
// has active quota/capacity cooldown evidence on the resolved target model (or
// model-agnostic auth quota) that credits fallback is permitted to bypass.
// Healthy or untried credentials return false so paid credits are never used
// before free-tier quota is exhausted.
func antigravityCreditsHasActiveBypassableCooldown(ctx context.Context, auth *Auth, routeModel, targetModel string, opts cliproxyexecutor.Options, cfg *internalconfig.Config, now time.Time) bool {
	if hasActiveAntigravityCredentialLockout(auth, now) {
		return false
	}
	if observedModel := antigravityAttemptedModelForAuth(ctx, auth.ID); observedModel != "" {
		return antigravityCreditsStateHasActiveBypassableCooldown(auth, existingModelState(auth, observedModel), !sameCanonicalModelKey(observedModel, targetModel), now)
	}
	if requestedModel := antigravityRequestedTargetModel(ctx, auth, routeModel, targetModel, opts, cfg); requestedModel != "" {
		if antigravityCreditsStateHasActiveBypassableCooldown(auth, existingModelState(auth, requestedModel), true, now) {
			return true
		}
	} else if antigravityCreditsStateHasActiveBypassableCooldown(auth, existingModelState(auth, targetModel), false, now) {
		return true
	}
	// Only treat auth.Quota as target-model exhaustion evidence when auth has no
	// per-model states; otherwise auth.Quota may summarize exhaustion of a
	// different model while the target model's free tier is still healthy.
	if len(auth.ModelStates) == 0 && auth.Quota.Exceeded && (auth.Quota.Reason == "" || auth.Quota.Reason == "quota") && auth.Quota.NextRecoverAt.After(now) {
		if auth.LastError == nil {
			return true
		}
		if isQuotaCooldownResultError(auth.LastError) && isAntigravityCreditsQuota429(auth.LastError, antigravityCreditsRetryHintFromError(auth.LastError)) {
			return true
		}
	}
	return false
}

// An admitted credits retry can pay for model quota or non-forced 503 capacity
// exhaustion, but not bypass an independent, forced, or credential-level
// cooldown on the selected variant.
func antigravityCreditsAllowsTargetQuota(auth *Auth, state *ModelState, now time.Time) bool {
	if hasActiveAntigravityCredentialLockout(auth, now) || state == nil ||
		(statusCodeFromResult(state.LastError) == http.StatusPaymentRequired && (state.Unavailable || state.NextRetryAfter.After(now))) ||
		state.Status == StatusDisabled || effectiveModelForceUntil(state).After(now) ||
		state.nonCapacityCooldownUntil.After(now) {
		return false
	}
	blocked, _, next := availabilityBlock(state.Unavailable, state.Quota.Exceeded, state.NextRetryAfter, state.Quota.NextRecoverAt, now)
	if !blocked || next.IsZero() {
		return false
	}
	if state.Quota.Exceeded && state.Quota.NextRecoverAt.After(now) {
		if state.Quota.Reason != "quota" ||
			state.NextRetryAfter.After(state.Quota.NextRecoverAt) ||
			state.nonQuotaCooldownUntil.After(now) ||
			!isQuotaCooldownResultError(state.LastError) {
			return false
		}
		return isAntigravityCreditsQuota429(state.LastError, antigravityCreditsRetryHintFromError(state.LastError))
	}
	return isActiveCapacity503ModelState(state, now)
}

const antigravityCreditsRetryHintKey = "antigravity_credits_retry_hint_ns"

// Keep the upstream retry hint for the original admission rules; the remaining
// cooldown is not the same as the retry hint received when it began.
func recordAntigravityCreditsRetryHint(stateErr *Error, result Result) {
	if result.Provider != "antigravity" || result.RetryAfter == nil || !isQuotaCooldownResultError(stateErr) {
		return
	}
	if stateErr.Metadata == nil {
		stateErr.Metadata = make(map[string]string)
	}
	stateErr.Metadata[antigravityCreditsRetryHintKey] = strconv.FormatInt(int64(*result.RetryAfter), 10)
}

const antigravityTargetRejectedCode = "antigravity_target_rejected"

type antigravityTargetRejectedError struct{ error }

func (e antigravityTargetRejectedError) Unwrap() error { return e.error }

// RejectAntigravityTarget marks an already-blocked target as a routing miss,
// preserving the status and retry information without generating new feedback.
func RejectAntigravityTarget(err error) error {
	return antigravityTargetRejectedError{error: err}
}

func antigravityResultModel(ctx context.Context, result Result) string {
	if result.Provider != "antigravity" {
		return ""
	}
	return canonicalModelKey(cliproxyexecutor.UpstreamAttemptModel(ctx))
}

func antigravityTargetRejected(result Result) bool {
	return result.Provider == "antigravity" && result.Error != nil && result.Error.Code == antigravityTargetRejectedCode
}

func antigravityRequestedTargetModel(ctx context.Context, auth *Auth, routeModel, checkModel string, opts cliproxyexecutor.Options, cfg *internalconfig.Config) string {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		return ""
	}
	thinkingModel := strings.TrimSpace(checkModel)
	if thinkingModel == "" || (!thinking.ParseSuffix(thinkingModel).HasSuffix && thinking.ParseSuffix(routeModel).HasSuffix) {
		thinkingModel = strings.TrimSpace(routeModel)
	}
	if thinkingModel == "" {
		return ""
	}
	from := strings.TrimSpace(opts.SourceFormat.String())
	if from == "" {
		from = "antigravity"
	}
	level := thinking.RequestedAntigravityThinkingLevel(opts.OriginalRequest, from, thinkingModel)
	if level == "" {
		return ""
	}
	baseModel := strings.TrimSpace(thinking.ParseSuffix(checkModel).ModelName)
	if baseModel == "" {
		baseModel = strings.TrimSpace(checkModel)
	}
	if baseModel == "" {
		baseModel = strings.TrimSpace(thinking.ParseSuffix(routeModel).ModelName)
	}
	if baseModel == "" {
		return ""
	}
	selected := SelectAntigravityModel(ctx, auth, baseModel, string(level), cfg)
	if selected.ID == "" || sameCanonicalModelKey(selected.ID, checkModel) {
		return ""
	}
	return selected.ID
}

func hasRequestedAntigravityThinkingLevel(routeModel string, opts cliproxyexecutor.Options) bool {
	if len(opts.OriginalRequest) == 0 && !thinking.ParseSuffix(routeModel).HasSuffix {
		return false
	}
	from := strings.TrimSpace(opts.SourceFormat.String())
	if from == "" {
		from = "antigravity"
	}
	return thinking.RequestedAntigravityThinkingLevel(opts.OriginalRequest, from, strings.TrimSpace(routeModel)) != ""
}

func hasAntigravityModelStates(auths []*Auth) bool {
	for _, candidate := range auths {
		if candidate != nil && len(candidate.ModelStates) > 0 && strings.EqualFold(strings.TrimSpace(candidate.Provider), "antigravity") {
			return true
		}
	}
	return false
}

// isAuthBlockedForAntigravitySelectionModel checks whether auth is blocked for
// checkModel, and when an Antigravity candidate is blocked on checkModel, re-checks
// against the resolved thinking variant (if different). Keeping healthy checkModels
// untouched preserves post-auth variant interceptors while ensuring a cooldown on
// one tier (e.g. gemini-4-neon-medium) does not block a healthy sibling tier
// (e.g. gemini-4-neon-high).
func isAuthBlockedForAntigravitySelectionModel(
	ctx context.Context,
	auth *Auth,
	routeModel, checkModel string,
	opts cliproxyexecutor.Options,
	cfg *internalconfig.Config,
	now time.Time,
) (bool, blockReason, time.Time, string) {
	return isAuthBlockedForAntigravitySelectionModelWithExpiry(ctx, auth, routeModel, checkModel, opts, cfg, now, false)
}

func isAuthBlockedForAntigravitySelectionModelWithExpiry(
	ctx context.Context,
	auth *Auth,
	routeModel, checkModel string,
	opts cliproxyexecutor.Options,
	cfg *internalconfig.Config,
	now time.Time,
	ignoreTokenExpiry bool,
) (bool, blockReason, time.Time, string) {
	blocked, reason, next := isAuthBlockedForModelWithOptions(ctx, auth, checkModel, now, ignoreTokenExpiry, opts.Headers)
	if !blocked || auth == nil || len(auth.ModelStates) == 0 || !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		return blocked, reason, next, checkModel
	}
	requestedTarget := antigravityRequestedTargetModel(ctx, auth, routeModel, checkModel, opts, cfg)
	if requestedTarget == "" {
		return blocked, reason, next, checkModel
	}
	targetBlocked, targetReason, targetNext := isAuthBlockedForModelWithOptions(ctx, auth, requestedTarget, now, ignoreTokenExpiry, opts.Headers)
	return targetBlocked, targetReason, targetNext, requestedTarget
}

// antigravityPostInterceptTargetBlockedError revalidates model availability after
// RequestAfterAuthInterceptor may have rewritten the request body (for example,
// removing thinkingLevel HIGH or changing it back to a cooled base/sibling tier).
func antigravityPostInterceptTargetBlockedError(
	ctx context.Context,
	auth *Auth,
	routeModel, checkModel string,
	reqPayload []byte,
	opts cliproxyexecutor.Options,
	cfg *internalconfig.Config,
	now time.Time,
) error {
	if opts.RequestAfterAuthInterceptor == nil || auth == nil || len(auth.ModelStates) == 0 || !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		return nil
	}
	checkOpts := opts
	if len(checkOpts.OriginalRequest) == 0 && len(reqPayload) > 0 {
		checkOpts.OriginalRequest = reqPayload
	}
	if AntigravityCreditsRequested(ctx) {
		requestedTarget := antigravityRequestedTargetModel(ctx, auth, routeModel, checkModel, checkOpts, cfg)
		switched := requestedTarget != "" && !sameCanonicalModelKey(requestedTarget, checkModel)
		effectiveModel := checkModel
		if switched {
			effectiveModel = requestedTarget
		}
		allowed := !hasActiveAntigravityCredentialLockout(auth, now)
		if allowed {
			state := existingModelState(auth, effectiveModel)
			if switched {
				allowed = antigravityCreditsAllowsSwitchedModelState(auth, state, now)
			} else {
				allowed = antigravityCreditsAllowsModelState(auth, state, now)
			}
		}
		if allowed {
			return nil
		}
		_, _, next := isAuthBlockedForModelForRequest(ctx, auth, effectiveModel, now, checkOpts.Headers)
		resetIn := next.Sub(now)
		if resetIn < 0 {
			resetIn = 0
		}
		return RejectAntigravityTarget(newModelCooldownError(effectiveModel, "antigravity", resetIn))
	}
	blocked, _, next, effectiveModel := isAuthBlockedForAntigravitySelectionModelWithExpiry(ctx, auth, routeModel, checkModel, checkOpts, cfg, now, true)
	if !blocked {
		return nil
	}
	resetIn := next.Sub(now)
	if resetIn < 0 {
		resetIn = 0
	}
	return RejectAntigravityTarget(newModelCooldownError(effectiveModel, "antigravity", resetIn))
}

func isAuthBlockedByQuotaOrAuthForAntigravityRequest(ctx context.Context, auth *Auth, routeModel, checkModel string, opts cliproxyexecutor.Options, cfg *internalconfig.Config, now time.Time, clientHeaders ...http.Header) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") || len(auth.ModelStates) == 0 {
		return isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, auth, checkModel, now, clientHeaders...)
	}
	// Prefer the actual target model observed on this request over inferring from
	// the pre-interceptor request body so a cooldown on a different variant cannot
	// override the executed variant's classification.
	if observedModel := antigravityAttemptedModelForAuth(ctx, auth.ID); observedModel != "" {
		return isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, auth, observedModel, now, clientHeaders...)
	}
	if requestedModel := antigravityRequestedTargetModel(ctx, auth, routeModel, checkModel, opts, cfg); requestedModel != "" {
		return isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, auth, requestedModel, now, clientHeaders...)
	}
	return isAuthBlockedByQuotaOrAuthForModelForRequest(ctx, auth, checkModel, now, clientHeaders...)
}

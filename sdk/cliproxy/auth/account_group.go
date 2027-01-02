package auth

import (
	"context"
	"sort"
	"strings"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// MetadataKeyLoginAt is the credential metadata key holding the RFC 3339 UTC time at which the login that produced the credential completed. Credentials created before the key existed do not carry it.
const MetadataKeyLoginAt = "logged_in_at"

// AuthLoginTime returns the login time recorded in the credential metadata and whether a valid one is present.
func AuthLoginTime(auth *Auth) (time.Time, bool) {
	if auth == nil {
		return time.Time{}, false
	}
	raw, ok := auth.Metadata[MetadataKeyLoginAt].(string)
	if !ok {
		return time.Time{}, false
	}
	parsed, errParse := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if errParse != nil {
		return time.Time{}, false
	}
	return parsed, true
}

// AccountGroupKey returns the quota identity shared by every login of one Claude account, or "" when auth forms its own group. Logins group on account_uuid within one organization, because one account can log into several organizations and each organization has its own quota. Other providers are never grouped.
func AccountGroupKey(auth *Auth) string {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return ""
	}
	account, _ := auth.Metadata["account_uuid"].(string)
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return ""
	}
	organization, _ := auth.Metadata["organization_uuid"].(string)
	return "claude\x00" + account + "\x00" + strings.ToLower(strings.TrimSpace(organization))
}

func accountGroupKey(auth *Auth) string {
	return AccountGroupKey(auth)
}

func isModelStateDisabled(auth *Auth, modelKey string) bool {
	if auth == nil || modelKey == "" {
		return false
	}
	state := existingModelState(auth, modelKey)
	return state != nil && state.Status == StatusDisabled
}

func hasNewlyDisabledModelState(before, after *Auth) bool {
	if before == nil || after == nil || len(after.ModelStates) == 0 {
		return false
	}
	for modelKey, curr := range after.ModelStates {
		if modelKey == "" || curr == nil || curr.Status != StatusDisabled {
			continue
		}
		if prev := existingModelState(before, modelKey); prev == nil || prev.Status != StatusDisabled {
			return true
		}
	}
	return false
}

func hasReenabledModelState(before, after *Auth) bool {
	if before == nil || after == nil || len(before.ModelStates) == 0 {
		return false
	}
	for modelKey, prev := range before.ModelStates {
		if modelKey == "" || prev == nil || prev.Status != StatusDisabled {
			continue
		}
		if curr := existingModelState(after, modelKey); curr == nil || curr.Status != StatusDisabled {
			return true
		}
	}
	return false
}

func hasUnwrappedActiveCredentialModelState(auth *Auth, now time.Time) bool {
	if auth == nil || !(auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)) {
		return false
	}
	for _, state := range auth.ModelStates {
		if state == nil || state.Status == StatusDisabled {
			continue
		}
		if !state.credentialQuotaPropagated || !state.Quota.Exceeded || state.Quota.Reason != "credential_quota" || state.Quota.NextRecoverAt.Before(auth.Quota.NextRecoverAt) {
			return true
		}
	}
	return false
}

func releaseStaleCredentialWrapsOnReenabledModels(beforeSave, beforeLive, after *Auth, now time.Time) bool {
	if after == nil || len(after.ModelStates) == 0 {
		return false
	}
	changed := false
	for modelKey, state := range after.ModelStates {
		if modelKey == "" || state == nil || state.Status == StatusDisabled {
			continue
		}
		wasDisabled := false
		if prev := existingModelState(beforeSave, modelKey); prev != nil && prev.Status == StatusDisabled {
			wasDisabled = true
		}
		if !wasDisabled {
			if prev := existingModelState(beforeLive, modelKey); prev != nil && prev.Status == StatusDisabled {
				wasDisabled = true
			}
		}
		if !wasDisabled {
			continue
		}
		if state.credentialQuotaPropagated || strings.TrimSpace(state.Quota.Reason) == "credential_quota" {
			releaseModelWrap(state, now)
			changed = true
		}
	}
	return changed
}

// AccountLoginBefore reports whether login a ranks before login b within an account group. Logins with a recorded login time rank first, earliest first; logins without one rank after them by auth ID, which is also the tie-break. The ID is used rather than CreatedAt because file-backed stores derive CreatedAt from the file modification time, which every token refresh rewrites, so it would reorder the group on each refresh.
func AccountLoginBefore(a, b *Auth) bool {
	aTime, aOK := AuthLoginTime(a)
	bTime, bOK := AuthLoginTime(b)
	if aOK != bOK {
		return aOK
	}
	if aOK && !aTime.Equal(bTime) {
		return aTime.Before(bTime)
	}
	return a.ID < b.ID
}

func accountLoginBefore(a, b *Auth) bool {
	return AccountLoginBefore(a, b)
}

// collapseAccountGroups keeps only the first login, in login order, of each account group in
// auths and preserves the order of the survivors, so a selection strategy sees an account as
// one candidate. auths must hold only eligible candidates: the first eligible login serves and
// the others stand by until it becomes unavailable. auths is returned unchanged when no two
// candidates share a group.
func collapseAccountGroups(auths []*Auth) []*Auth {
	if len(auths) < 2 {
		return auths
	}
	var leaders map[string]*Auth
	grouped := false
	for _, auth := range auths {
		key := accountGroupKey(auth)
		if key == "" {
			continue
		}
		if leaders == nil {
			leaders = make(map[string]*Auth)
		}
		current, seen := leaders[key]
		if !seen {
			leaders[key] = auth
			continue
		}
		grouped = true
		if accountLoginBefore(auth, current) {
			leaders[key] = auth
		}
	}
	if !grouped {
		return auths
	}
	collapsed := make([]*Auth, 0, len(leaders))
	for _, auth := range auths {
		if key := accountGroupKey(auth); key == "" || leaders[key] == auth {
			collapsed = append(collapsed, auth)
		}
	}
	return collapsed
}

// scheduledAccountLeaderPredicate narrows predicate so that, of the entries sharing an account
// group, only the first in login order that predicate accepts passes. Entries outside a group
// are judged by predicate alone. predicate is returned unchanged when no two accepted entries
// share a group.
func scheduledAccountLeaderPredicate(entries []*scheduledAuth, predicate func(*scheduledAuth) bool) func(*scheduledAuth) bool {
	var leaders map[string]*scheduledAuth
	grouped := false
	for _, entry := range entries {
		if entry == nil || entry.auth == nil || entry.meta == nil || entry.meta.accountGroup == "" {
			continue
		}
		if predicate != nil && !predicate(entry) {
			continue
		}
		if leaders == nil {
			leaders = make(map[string]*scheduledAuth)
		}
		current, seen := leaders[entry.meta.accountGroup]
		if !seen {
			leaders[entry.meta.accountGroup] = entry
			continue
		}
		grouped = true
		if accountLoginBefore(entry.auth, current.auth) {
			leaders[entry.meta.accountGroup] = entry
		}
	}
	if !grouped {
		return predicate
	}
	return func(entry *scheduledAuth) bool {
		if predicate != nil && !predicate(entry) {
			return false
		}
		if entry == nil || entry.meta == nil || entry.meta.accountGroup == "" {
			return true
		}
		return leaders[entry.meta.accountGroup] == entry
	}
}

func normalizeAccountGroupQuotaScope(auth *Auth, modelKey string, result Result) bool {
	if result.CredentialScope {
		return true
	}
	if modelKey != "" || result.Success || AccountGroupKey(auth) == "" {
		return false
	}
	return !shouldSkipCredentialCooldown(result.Error) && isQuotaCooldownResultError(result.Error)
}

// hasActiveAuthQuotaCooldown reports whether auth holds a live credential-wide quota cooldown, including a legacy auth-only "quota" cooldown recorded with no per-model states. When ModelStates is non-empty, Reason == "quota" on Auth is only an aggregate of model cooldowns and must not be promoted to credential scope.
func hasActiveAuthQuotaCooldown(auth *Auth, now time.Time) bool {
	if auth == nil || !auth.Quota.Exceeded || !auth.Quota.NextRecoverAt.After(now) {
		return false
	}
	if auth.Quota.Reason == "credential_quota" {
		return true
	}
	return auth.Quota.Reason == "quota" && len(auth.ModelStates) == 0
}

func authQuotaObservedAt(auth *Auth, now time.Time) time.Time {
	if auth == nil {
		return time.Time{}
	}
	if !auth.QuotaObservedAt.IsZero() {
		return auth.QuotaObservedAt
	}
	// CredentialObservedAt belongs to the quota only when no independent failure was recorded after it, whether or not that failure has since expired. An active quota was observed after this login's last reset, so a feedback time at or before that reset belongs to a released window.
	if hasActiveAuthQuotaCooldown(auth, now) && auth.nonQuotaCooldownRecordedSeq <= auth.quotaRecordedSeq &&
		auth.nonQuotaCooldownUntil.IsZero() && !auth.credentialRetryAfter.After(now) && !auth.nonAuthCredentialRetryAfter.After(now) &&
		auth.CredentialObservedAt.After(laterTime(auth.QuotaResetAt, auth.FullQuotaResetAt)) {
		return auth.CredentialObservedAt
	}
	return time.Time{}
}

func modelStateQuotaObservedAt(state *ModelState, now time.Time) time.Time {
	if state == nil {
		return time.Time{}
	}
	if !state.QuotaObservedAt.IsZero() {
		return state.QuotaObservedAt
	}
	// As for authQuotaObservedAt, LastObservedAt stands in only when it postdates the state's last reset.
	if state.Quota.Exceeded && state.Quota.Reason == "quota" && state.Quota.NextRecoverAt.After(now) &&
		state.nonQuotaCooldownRecordedSeq <= state.quotaRecordedSeq &&
		state.NonQuota == nil && state.nonQuotaCooldownUntil.IsZero() &&
		state.LastObservedAt.After(laterTime(state.QuotaResetAt, state.QuotaResetFenceAt)) {
		return state.LastObservedAt
	}
	return time.Time{}
}

// authQuotaRecordedSeq returns the execution sequence that recorded auth's credential-wide quota, or 0 when it is unknown. The combined cooldown clock stands in for a missing quota sequence only when no independent failure has ever claimed that clock, because an expired failure leaves its own sequence there, and only when the quota has no observation time of its own, because a window recorded with a time but no sequence keeps an earlier window's sequence on that clock.
func authQuotaRecordedSeq(auth *Auth, now time.Time) uint64 {
	if auth == nil {
		return 0
	}
	if auth.quotaRecordedSeq > 0 {
		return auth.quotaRecordedSeq
	}
	if hasActiveAuthQuotaCooldown(auth, now) && auth.nonQuotaCooldownRecordedSeq == 0 && auth.QuotaObservedAt.IsZero() &&
		!auth.nonQuotaCooldownUntil.After(now) && !auth.credentialRetryAfter.After(now) && !auth.nonAuthCredentialRetryAfter.After(now) {
		return auth.cooldownRecordedSeq
	}
	return 0
}

// modelStateQuotaRecordedSeq is authQuotaRecordedSeq for a model-scoped quota.
func modelStateQuotaRecordedSeq(state *ModelState, now time.Time) uint64 {
	if state == nil {
		return 0
	}
	if state.quotaRecordedSeq > 0 {
		return state.quotaRecordedSeq
	}
	if state.Quota.Exceeded && state.Quota.Reason == "quota" && state.Quota.NextRecoverAt.After(now) &&
		state.nonQuotaCooldownRecordedSeq == 0 && state.QuotaObservedAt.IsZero() &&
		state.NonQuota == nil && !state.nonQuotaCooldownUntil.After(now) {
		return state.cooldownRecordedSeq
	}
	return 0
}

func sanitizeSharedQuotaError(quota QuotaState, lastErr *Error, statusMessage string) (*Error, string) {
	reason := strings.TrimSpace(quota.Reason)
	if reason == "" {
		reason = "quota"
	}
	if lastErr == nil || !isQuotaCooldownResultError(lastErr) || isUnauthorizedModelError(lastErr) {
		return nil, reason
	}
	cleaned := cloneError(lastErr)
	if isForceCooldownError(cleaned) {
		cleaned.Code = ""
	}
	isUnsafeMsg := func(s string) bool {
		if s == "" {
			return true
		}
		lower := strings.ToLower(s)
		return isNonQuotaChallengeReason(s) ||
			s == ErrorCodeForceCooldown ||
			strings.EqualFold(s, "tos_violation") ||
			strings.Contains(lower, "unauthorized") ||
			isInvalidGrantErrorMessage(s)
	}
	msg := strings.TrimSpace(statusMessage)
	if isUnsafeMsg(msg) {
		msg = strings.TrimSpace(cleaned.Message)
	}
	if isUnsafeMsg(msg) {
		msg = reason
	}
	return cleaned, msg
}

func extractReporterQuotaCooldown(reporter *Auth, modelKey string, credentialScope bool, now time.Time) (QuotaState, *Error, string, uint64, time.Time, bool) {
	if reporter == nil {
		return QuotaState{}, nil, "", 0, time.Time{}, false
	}
	if credentialScope || modelKey == "" {
		if !hasActiveAuthQuotaCooldown(reporter, now) {
			return QuotaState{}, nil, "", 0, time.Time{}, false
		}
		seq := authQuotaRecordedSeq(reporter, now)
		obs := authQuotaObservedAt(reporter, now)
		sanitizedErr, sanitizedMsg := sanitizeSharedQuotaError(reporter.Quota, reporter.LastError, reporter.StatusMessage)
		return reporter.Quota, sanitizedErr, sanitizedMsg, seq, obs, true
	}
	state := existingModelState(reporter, modelKey)
	if modelKey == "" || state == nil {
		return QuotaState{}, nil, "", 0, time.Time{}, false
	}
	// When an active credential quota wraps this model state, the model's own deadline lives on credentialQuotaShadow rather than the outer credential wrapper.
	if state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota" {
		shadow := state.credentialQuotaShadow
		if shadow == nil || !shadow.Quota.Exceeded || shadow.Quota.Reason != "quota" || !shadow.Quota.NextRecoverAt.After(now) {
			return QuotaState{}, nil, "", 0, time.Time{}, false
		}
		seq := max(modelStateQuotaRecordedSeq(shadow, now), state.quotaRecordedSeq)
		obs := laterTime(modelStateQuotaObservedAt(shadow, now), state.QuotaObservedAt)
		sanitizedErr, sanitizedMsg := sanitizeSharedQuotaError(shadow.Quota, shadow.LastError, shadow.StatusMessage)
		return shadow.Quota, sanitizedErr, sanitizedMsg, seq, obs, true
	}
	if !state.Quota.Exceeded || state.Quota.Reason != "quota" || !state.Quota.NextRecoverAt.After(now) {
		return QuotaState{}, nil, "", 0, time.Time{}, false
	}
	seq := modelStateQuotaRecordedSeq(state, now)
	obs := modelStateQuotaObservedAt(state, now)
	sanitizedErr, sanitizedMsg := sanitizeSharedQuotaError(state.Quota, state.LastError, state.StatusMessage)
	return state.Quota, sanitizedErr, sanitizedMsg, seq, obs, true
}

func verificationResetFenceAt(observedAt, startedAt time.Time) time.Time {
	if !startedAt.IsZero() && (observedAt.IsZero() || !startedAt.After(observedAt)) {
		return startedAt
	}
	return observedAt
}

func releaseSiblingCredentialQuota(sibling, reporter *Auth, executionSeq, fallbackSeq uint64, observedAt, startedAt, now time.Time) bool {
	if sibling == nil {
		return false
	}
	recoverySeq := executionSeq
	if recoverySeq == 0 && reporter != nil {
		recoverySeq = reporter.quotaResetSeq
	}
	if recoverySeq == 0 {
		recoverySeq = fallbackSeq
	}
	releaseObservedAt := observedAt
	if releaseObservedAt.IsZero() && reporter != nil && executionSeq == 0 {
		releaseObservedAt = reporter.QuotaResetAt
	}
	releaseFenceAt := verificationResetFenceAt(releaseObservedAt, startedAt)
	hasActiveCredQuota := hasActiveAuthQuotaCooldown(sibling, now)
	siblingQuotaObserved := authQuotaObservedAt(sibling, now)
	if !releaseObservedAt.IsZero() && !siblingQuotaObserved.IsZero() && !releaseObservedAt.After(siblingQuotaObserved) {
		return false
	}
	if !releaseFenceAt.IsZero() && !sibling.QuotaResetAt.IsZero() && !releaseFenceAt.After(sibling.QuotaResetAt) {
		return false
	}
	if !startedAt.IsZero() && !siblingQuotaObserved.IsZero() && !startedAt.After(siblingQuotaObserved) {
		return false
	}
	if !hasActiveCredQuota {
		if executionSeq > 0 && sibling.quotaRecordedSeq > 0 && executionSeq <= sibling.quotaRecordedSeq {
			return false
		}
		advanced := false
		if recoverySeq > sibling.quotaResetSeq {
			sibling.quotaResetSeq = recoverySeq
			advanced = true
		}
		if !releaseFenceAt.IsZero() && releaseFenceAt.After(sibling.QuotaResetAt) {
			sibling.QuotaResetAt = releaseFenceAt
			advanced = true
		}
		return advanced
	}
	if siblingRecordedSeq := authQuotaRecordedSeq(sibling, now); executionSeq > 0 && siblingRecordedSeq > 0 && executionSeq <= siblingRecordedSeq {
		return false
	}
	if effectiveCredQuotaForceUntil(sibling).After(now) || sibling.quotaForceCooldownUntil.After(now) {
		return false
	}
	preserveAuthOnlyRetryBeforeModelState(sibling, now)
	releaseCredentialQuota(sibling, sibling.Clone(), now, false)
	if recoverySeq > sibling.quotaResetSeq {
		sibling.quotaResetSeq = recoverySeq
	}
	if !releaseFenceAt.IsZero() {
		sibling.QuotaResetAt = laterTime(sibling.QuotaResetAt, releaseFenceAt)
	}
	return true
}

func finalizeSiblingModelQuotaRelease(sibling *Auth, now time.Time) {
	preserveAuthOnlyRetryBeforeModelState(sibling, now)
	updateAggregatedAvailability(sibling, now)
	if sibling.Unavailable && sibling.Status == StatusActive {
		sibling.Status = StatusError
	}
	if sibling.Unavailable && sibling.LastError == nil && sibling.nonAuthCredentialLastError != nil && sibling.nonAuthCredentialRetryAfter.After(now) {
		sibling.LastError = cloneError(sibling.nonAuthCredentialLastError)
		sibling.StatusMessage = sibling.nonAuthCredentialLastError.Message
	}
	if !sibling.Disabled && sibling.Status != StatusDisabled && !sibling.Unavailable && !hasUnauthorizedAuthFailure(sibling) &&
		(!hasModelError(sibling, now) || recoveredModelSummary(sibling, now)) && !effectiveAuthForceUntil(sibling).After(now) {
		sibling.LastError = nil
		sibling.StatusMessage = ""
		sibling.Status = StatusActive
	}
}

func stripWrappedShadowModelQuota(sibling *Auth, state *ModelState, recoverySeq uint64, releaseFenceAt, now time.Time) {
	wasDisabled := state.Status == StatusDisabled
	shadow := state.credentialQuotaShadow
	if restoreModelNonQuotaAfterQuotaRelease(shadow, now) {
		if !releaseFenceAt.IsZero() {
			shadow.QuotaResetFenceAt = laterTime(shadow.QuotaResetFenceAt, releaseFenceAt)
		}
		if recoverySeq > shadow.quotaResetSeq {
			shadow.quotaResetSeq = recoverySeq
		}
	} else {
		if shadow.nonQuotaCooldownRecordedSeq > shadow.cooldownExpiredSeq {
			shadow.cooldownExpiredSeq = shadow.nonQuotaCooldownRecordedSeq
		}
		state.LastObservedAt = laterTime(state.LastObservedAt, shadow.LastObservedAt)
		resetModelState(shadow, shadow.UpdatedAt)
		if recoverySeq > shadow.quotaResetSeq {
			shadow.quotaResetSeq = recoverySeq
		}
		preserveModelStateRecoveryWatermarks(state, shadow)
		state.credentialQuotaShadow = nil
	}
	if recoverySeq > state.quotaResetSeq {
		state.quotaResetSeq = recoverySeq
	}
	if !releaseFenceAt.IsZero() {
		state.QuotaResetFenceAt = laterTime(state.QuotaResetFenceAt, releaseFenceAt)
	}
	credQuotaActive := sibling.Quota.Exceeded && sibling.Quota.Reason == "credential_quota" && sibling.Quota.NextRecoverAt.After(now)
	credForceUntil := effectiveCredQuotaForceUntil(sibling)
	credForceActive := credForceUntil.After(now)
	if credQuotaActive || credForceActive {
		var retryUntil time.Time
		if credQuotaActive {
			applyCooldownFields(&state.Quota, sibling.Quota)
			retryUntil = sibling.Quota.NextRecoverAt
		} else {
			applyCooldownFields(&state.Quota, QuotaState{})
		}
		if credForceActive && credForceUntil.After(retryUntil) {
			retryUntil = credForceUntil
		}
		if state.credentialQuotaShadow != nil && state.credentialQuotaShadow.NextRetryAfter.After(retryUntil) {
			retryUntil = state.credentialQuotaShadow.NextRetryAfter
		}
		if state.nonQuotaCooldownUntil.After(retryUntil) {
			retryUntil = state.nonQuotaCooldownUntil
		}
		if state.forceCooldownUntil.After(retryUntil) {
			retryUntil = state.forceCooldownUntil
		}
		state.NextRetryAfter = retryUntil
		state.Unavailable = true
		state.Status = StatusError
		if wasDisabled {
			state.Status = StatusDisabled
		}
		state.AccountEventAt = laterTime(state.AccountEventAt, now)
	} else {
		if wasDisabled {
			releaseDisabledModelWrap(state, now)
		} else {
			releaseModelWrap(state, now)
		}
		state.AccountEventAt = laterTime(state.AccountEventAt, now)
		if recoverySeq > state.quotaResetSeq {
			state.quotaResetSeq = recoverySeq
		}
		if sibling.Quota.Reason == "credential_quota" {
			releaseCredentialQuota(sibling, sibling.Clone(), now, false)
		}
	}
	finalizeSiblingModelQuotaRelease(sibling, now)
}

func isIndefiniteDisabledModelFailure(state *ModelState, lastErr *Error, statusMessage string, unavailable bool) bool {
	if !unavailable {
		return false
	}
	if isTOSViolationResultError(lastErr) || strings.EqualFold(strings.TrimSpace(statusMessage), "tos_violation") {
		return true
	}
	if lastErr == nil || isQuotaCooldownResultError(lastErr) {
		return false
	}
	if state != nil {
		if !state.nonQuotaCooldownUntil.IsZero() {
			return false
		}
		if !state.forceCooldownUntil.IsZero() && !state.forceCooldownUntil.Equal(state.quotaForceCooldownUntil) {
			return false
		}
		if state.NonQuota != nil && (!state.NonQuota.ForceUntil.IsZero() || !state.NonQuota.Challenge.NextRecoverAt.IsZero()) {
			return false
		}
		if shadow := state.credentialQuotaShadow; shadow != nil &&
			(!shadow.NextRetryAfter.IsZero() || !shadow.nonQuotaCooldownUntil.IsZero() || !shadow.forceCooldownUntil.IsZero() || !shadow.Quota.NextRecoverAt.IsZero()) {
			return false
		}
	}
	if status := statusCodeFromResult(lastErr); status != 0 && LegacyRequestCooldownStatus(status) {
		return false
	}
	return true
}

func stripDirectModelQuota(sibling *Auth, state *ModelState, recoverySeq uint64, releaseFenceAt, now time.Time) {
	wasDisabled := state.Status == StatusDisabled
	prevLastError := state.LastError
	prevStatusMessage := state.StatusMessage
	prevUnavailable := state.Unavailable
	keepIndefinite := wasDisabled && isIndefiniteDisabledModelFailure(state, prevLastError, prevStatusMessage, prevUnavailable)
	if restoreModelNonQuotaAfterQuotaRelease(state, now) {
		if wasDisabled {
			state.Status = StatusDisabled
		}
		if recoverySeq > state.quotaResetSeq {
			state.quotaResetSeq = recoverySeq
		}
	} else {
		if state.nonQuotaCooldownRecordedSeq > state.cooldownExpiredSeq {
			state.cooldownExpiredSeq = state.nonQuotaCooldownRecordedSeq
		}
		prevAccountEventAt := state.AccountEventAt
		resetModelState(state, state.UpdatedAt)
		state.AccountEventAt = laterTime(prevAccountEventAt, now)
		if wasDisabled {
			state.Status = StatusDisabled
			if keepIndefinite {
				state.LastError = cloneError(prevLastError)
				state.StatusMessage = prevStatusMessage
				state.Unavailable = prevUnavailable
			}
		}
		if recoverySeq > state.quotaResetSeq {
			state.quotaResetSeq = recoverySeq
		}
	}
	if !releaseFenceAt.IsZero() {
		state.QuotaResetFenceAt = laterTime(state.QuotaResetFenceAt, releaseFenceAt)
	}
	finalizeSiblingModelQuotaRelease(sibling, now)
}

func releaseSiblingModelQuota(sibling, reporter *Auth, modelKey string, executionSeq, fallbackSeq uint64, observedAt, startedAt, now time.Time) bool {
	if sibling == nil || modelKey == "" {
		return false
	}
	recoverySeq := executionSeq
	releaseObservedAt := observedAt
	if reporter != nil {
		if reporterState := existingModelState(reporter, modelKey); reporterState != nil {
			if recoverySeq == 0 {
				if reporterState.quotaResetSeq > 0 {
					recoverySeq = reporterState.quotaResetSeq
				} else if reporterState.credentialQuotaShadow != nil && reporterState.credentialQuotaShadow.quotaResetSeq > 0 {
					recoverySeq = reporterState.credentialQuotaShadow.quotaResetSeq
				}
			}
			if releaseObservedAt.IsZero() && executionSeq == 0 {
				releaseObservedAt = laterTime(reporterState.QuotaResetAt, reporterState.QuotaResetFenceAt)
				if shadow := reporterState.credentialQuotaShadow; shadow != nil {
					releaseObservedAt = laterTime(releaseObservedAt, laterTime(shadow.QuotaResetAt, shadow.QuotaResetFenceAt))
				}
			}
		}
	}
	if recoverySeq == 0 {
		recoverySeq = fallbackSeq
	}
	releaseFenceAt := verificationResetFenceAt(releaseObservedAt, startedAt)
	state := existingModelState(sibling, modelKey)
	if state == nil {
		if recoverySeq > 0 || !releaseFenceAt.IsZero() {
			preserveAuthOnlyRetryBeforeModelState(sibling, now)
			promoteLegacyAuthQuotaBeforeModelState(sibling, now)
			state = ensureModelState(sibling, modelKey)
			state.Status = StatusActive
			state.quotaResetSeq = recoverySeq
			if !releaseFenceAt.IsZero() {
				state.QuotaResetFenceAt = releaseFenceAt
			}
			return true
		}
		return false
	}
	if isModelQuotaOwnedByCredential(sibling, state, now) {
		return false
	}
	siblingQuotaObserved := modelStateQuotaObservedAt(state, now)
	siblingResetAt := laterTime(state.QuotaResetAt, state.QuotaResetFenceAt)
	if state.credentialQuotaShadow != nil {
		siblingQuotaObserved = laterTime(siblingQuotaObserved, modelStateQuotaObservedAt(state.credentialQuotaShadow, now))
		siblingResetAt = laterTime(siblingResetAt, laterTime(state.credentialQuotaShadow.QuotaResetAt, state.credentialQuotaShadow.QuotaResetFenceAt))
	}
	if !releaseObservedAt.IsZero() && !siblingQuotaObserved.IsZero() && !releaseObservedAt.After(siblingQuotaObserved) {
		return false
	}
	if !releaseFenceAt.IsZero() && !siblingResetAt.IsZero() && !releaseFenceAt.After(siblingResetAt) {
		return false
	}
	startedBeforeSiblingQuota := !startedAt.IsZero() && !siblingQuotaObserved.IsZero() && !startedAt.After(siblingQuotaObserved)
	if !state.Quota.Exceeded || state.Quota.Reason != "quota" || !state.Quota.NextRecoverAt.After(now) {
		fenceAdvanced := false
		if shadow := state.credentialQuotaShadow; shadow != nil && shadow.Quota.Exceeded && shadow.Quota.Reason == "quota" && shadow.Quota.NextRecoverAt.After(now) {
			shadowSeq := modelStateQuotaRecordedSeq(shadow, now)
			if !shadow.quotaForceCooldownUntil.After(now) && !startedBeforeSiblingQuota && !(executionSeq > 0 && shadowSeq > 0 && executionSeq <= shadowSeq) {
				stripWrappedShadowModelQuota(sibling, state, recoverySeq, releaseFenceAt, now)
				return true
			}
		}
		stateQuotaSeq := state.quotaRecordedSeq
		if state.credentialQuotaShadow != nil && state.credentialQuotaShadow.quotaRecordedSeq > stateQuotaSeq {
			stateQuotaSeq = state.credentialQuotaShadow.quotaRecordedSeq
		}
		if !startedBeforeSiblingQuota && !(executionSeq > 0 && stateQuotaSeq > 0 && executionSeq <= stateQuotaSeq) {
			if recoverySeq > state.quotaResetSeq {
				state.quotaResetSeq = recoverySeq
				fenceAdvanced = true
			}
			if !releaseFenceAt.IsZero() {
				if releaseFenceAt.After(state.QuotaResetFenceAt) {
					fenceAdvanced = true
				}
				state.QuotaResetFenceAt = laterTime(state.QuotaResetFenceAt, releaseFenceAt)
			}
		}
		return fenceAdvanced
	}
	if startedBeforeSiblingQuota {
		return false
	}
	if stateRecordedSeq := modelStateQuotaRecordedSeq(state, now); executionSeq > 0 && stateRecordedSeq > 0 && executionSeq <= stateRecordedSeq {
		return false
	}
	if state.quotaForceCooldownUntil.After(now) {
		return false
	}
	stripDirectModelQuota(sibling, state, recoverySeq, releaseFenceAt, now)
	return true
}

type accountGroupRecoveryFences struct {
	credResetSeq      uint64
	credResetAt       time.Time
	allModelsResetSeq uint64
	allModelsResetAt  time.Time
	// modelResetSeq and modelResetAt are keyed by canonicalModelLookupKey, so a fence matches every case spelling of its model, as existingModelState does.
	modelResetSeq map[string]uint64
	modelResetAt  map[string]time.Time
	// modelNames maps each lookup key to the model spelling used when a missing model state is materialised for its fence.
	modelNames map[string]string
}

// model returns the group's reset fence for modelKey, matched case-insensitively.
func (f accountGroupRecoveryFences) model(modelKey string) (uint64, time.Time) {
	key := canonicalModelLookupKey(modelKey)
	return f.modelResetSeq[key], f.modelResetAt[key]
}

func clearModelQuotaForceDeadline(state *ModelState) {
	if state == nil {
		return
	}
	seedModelForceCooldownDeadline(state)
	force := state.forceCooldownUntil
	if force.Equal(state.quotaForceCooldownUntil) {
		force = time.Time{}
	}
	if f := state.NonQuota; f != nil {
		force = f.ForceUntil
	}
	state.forceCooldownUntil = force
	state.quotaForceCooldownUntil = time.Time{}
}

func collectAccountGroupRecoveryFencesForGroup(group, excludeID string, members []*Auth, groupState *accountGroupQuotaState) accountGroupRecoveryFences {
	var fences accountGroupRecoveryFences
	if group == "" {
		return fences
	}
	foldModel := func(modelName string, rSeq uint64, rAt time.Time) {
		modelName = canonicalModelKey(modelName)
		modelKey := canonicalModelLookupKey(modelName)
		if modelKey == "" || (rSeq == 0 && rAt.IsZero()) {
			return
		}
		if fences.modelNames == nil {
			fences.modelNames = make(map[string]string)
		}
		// Peers may spell the model differently; the smallest spelling keeps materialisation independent of map order.
		if name, ok := fences.modelNames[modelKey]; !ok || modelName < name {
			fences.modelNames[modelKey] = modelName
		}
		if rSeq > 0 {
			if fences.modelResetSeq == nil {
				fences.modelResetSeq = make(map[string]uint64)
			}
			if rSeq > fences.modelResetSeq[modelKey] {
				fences.modelResetSeq[modelKey] = rSeq
			}
		}
		if !rAt.IsZero() {
			if fences.modelResetAt == nil {
				fences.modelResetAt = make(map[string]time.Time)
			}
			fences.modelResetAt[modelKey] = laterTime(fences.modelResetAt[modelKey], rAt)
		}
	}
	foldAllModels := func(rSeq uint64, rAt time.Time) {
		if rSeq > fences.allModelsResetSeq {
			fences.allModelsResetSeq = rSeq
		}
		if rSeq > fences.credResetSeq {
			fences.credResetSeq = rSeq
		}
		fences.allModelsResetAt = laterTime(fences.allModelsResetAt, rAt)
		fences.credResetAt = laterTime(fences.credResetAt, rAt)
	}
	if groupState != nil {
		if groupState.credential.resetSeq > fences.credResetSeq {
			fences.credResetSeq = groupState.credential.resetSeq
		}
		fences.credResetAt = laterTime(fences.credResetAt, groupState.credential.resetAt)
		foldAllModels(groupState.allModelsResetSeq, groupState.allModelsResetAt)
		for _, entry := range groupState.models {
			if entry == nil {
				continue
			}
			foldModel(entry.model, entry.resetSeq, entry.resetAt)
		}
	}
	for _, peer := range members {
		if peer == nil || (excludeID != "" && peer.ID == excludeID) || AccountGroupKey(peer) != group {
			continue
		}
		if peer.quotaResetSeq > fences.credResetSeq {
			fences.credResetSeq = peer.quotaResetSeq
		}
		fences.credResetAt = laterTime(fences.credResetAt, peer.QuotaResetAt)
		foldAllModels(peer.fullQuotaResetSeq, peer.FullQuotaResetAt)
		for modelKey, state := range peer.ModelStates {
			if modelKey == "" || state == nil {
				continue
			}
			rSeq := state.quotaResetSeq
			rAt := laterTime(state.QuotaResetAt, state.QuotaResetFenceAt)
			if shadow := state.credentialQuotaShadow; shadow != nil {
				if shadow.quotaResetSeq > rSeq {
					rSeq = shadow.quotaResetSeq
				}
				rAt = laterTime(rAt, laterTime(shadow.QuotaResetAt, shadow.QuotaResetFenceAt))
			}
			foldModel(modelKey, rSeq, rAt)
		}
	}
	return fences
}

func collectAccountGroupRecoveryFences(target *Auth, peers []*Auth, groupState *accountGroupQuotaState) accountGroupRecoveryFences {
	if target == nil {
		return accountGroupRecoveryFences{}
	}
	return collectAccountGroupRecoveryFencesForGroup(AccountGroupKey(target), target.ID, peers, groupState)
}

func accountGroupFullFenceAdvances(target *Auth, fences accountGroupRecoveryFences) bool {
	if target == nil {
		return false
	}
	return (fences.allModelsResetSeq > 0 && fences.allModelsResetSeq > target.fullQuotaResetSeq) ||
		(!fences.allModelsResetAt.IsZero() && fences.allModelsResetAt.After(target.FullQuotaResetAt))
}

func applyAccountGroupAuthRecoveryFences(target *Auth, fences accountGroupRecoveryFences, fullFenceAdvances bool, now time.Time) bool {
	if target == nil {
		return false
	}
	changed := false
	effectiveCredResetSeq := max(fences.credResetSeq, fences.allModelsResetSeq)
	effectiveCredResetAt := laterTime(fences.credResetAt, fences.allModelsResetAt)
	hasAllModelsFence := fences.allModelsResetSeq > 0 || !fences.allModelsResetAt.IsZero()
	targetCredResetSeq := max(target.quotaResetSeq, target.fullQuotaResetSeq)
	targetCredResetAt := laterTime(target.QuotaResetAt, target.FullQuotaResetAt)
	credFenceAdvances := (fences.credResetSeq > 0 && fences.credResetSeq > targetCredResetSeq) ||
		(!fences.credResetAt.IsZero() && fences.credResetAt.After(targetCredResetAt))
	if hasActiveAuthQuotaCooldown(target, now) {
		qSeq := authQuotaRecordedSeq(target, now)
		qObs := authQuotaObservedAt(target, now)
		untrackedQuota := qSeq == 0 && qObs.IsZero()
		fullCredFenced := hasAllModelsFence &&
			(accountGroupQuotaValuesFencedByValues(qSeq, qObs, fences.allModelsResetSeq, fences.allModelsResetAt) ||
				(fullFenceAdvances && untrackedQuota))
		verifyCredFenced := (fences.credResetSeq > 0 || !fences.credResetAt.IsZero()) &&
			!effectiveCredQuotaForceUntil(target).After(now) &&
			!target.quotaForceCooldownUntil.After(now) &&
			(accountGroupQuotaValuesFencedByValues(qSeq, qObs, fences.credResetSeq, fences.credResetAt) ||
				(credFenceAdvances && untrackedQuota))
		if fullCredFenced || verifyCredFenced {
			preserveAuthOnlyRetryBeforeModelState(target, now)
			if fullCredFenced {
				if target.forceCooldownUntil.Equal(target.quotaForceCooldownUntil) {
					target.forceCooldownUntil = time.Time{}
				}
				target.quotaForceCooldownUntil = time.Time{}
			}
			releaseCredentialQuota(target, target.Clone(), now, false)
			changed = true
		}
	}
	if effectiveCredResetSeq > target.quotaResetSeq {
		target.quotaResetSeq = effectiveCredResetSeq
		changed = true
	}
	if !effectiveCredResetAt.IsZero() && effectiveCredResetAt.After(target.QuotaResetAt) {
		target.QuotaResetAt = effectiveCredResetAt
		changed = true
	}
	if fences.allModelsResetSeq > target.fullQuotaResetSeq {
		target.fullQuotaResetSeq = fences.allModelsResetSeq
		changed = true
	}
	if !fences.allModelsResetAt.IsZero() && fences.allModelsResetAt.After(target.FullQuotaResetAt) {
		target.FullQuotaResetAt = fences.allModelsResetAt
		changed = true
	}
	return changed
}

func applyAccountGroupModelRecoveryFence(target *Auth, modelKey string, fences accountGroupRecoveryFences, materializeMissing, fullFenceAdvances bool, now time.Time) bool {
	if target == nil || modelKey == "" {
		return false
	}
	canonKey := canonicalModelKey(modelKey)
	if canonKey == "" {
		return false
	}
	mSeq, mAt := fences.model(canonKey)
	rSeq := max(mSeq, fences.allModelsResetSeq)
	rAt := laterTime(mAt, fences.allModelsResetAt)
	if rSeq == 0 && rAt.IsZero() {
		return false
	}
	hasAllModelsFence := fences.allModelsResetSeq > 0 || !fences.allModelsResetAt.IsZero()
	changed := false
	state := existingModelState(target, canonKey)
	if state == nil {
		// The target's own full-reset watermark already fences every model, so a placeholder state would add nothing.
		coveredByFullFence := mSeq <= target.fullQuotaResetSeq && !mAt.After(target.FullQuotaResetAt)
		if !materializeMissing || coveredByFullFence {
			return false
		}
		preserveAuthOnlyRetryBeforeModelState(target, now)
		promoteLegacyAuthQuotaBeforeModelState(target, now)
		wrappedCred := target.Quota.Reason == "credential_quota" && target.Quota.NextRecoverAt.After(now)
		state = ensureModelState(target, canonKey)
		state.Status = StatusActive
		if wrappedCred {
			wrapFreshModelStateWithActiveCredentialQuota(target, state, now)
		}
		changed = true
	} else {
		stateResetSeq := state.quotaResetSeq
		stateResetAt := laterTime(state.QuotaResetAt, state.QuotaResetFenceAt)
		if shadow := state.credentialQuotaShadow; shadow != nil {
			if shadow.quotaResetSeq > stateResetSeq {
				stateResetSeq = shadow.quotaResetSeq
			}
			stateResetAt = laterTime(stateResetAt, laterTime(shadow.QuotaResetAt, shadow.QuotaResetFenceAt))
		}
		stateFullFenceAdvances := fullFenceAdvances &&
			((fences.allModelsResetSeq > 0 && fences.allModelsResetSeq > stateResetSeq) ||
				(!fences.allModelsResetAt.IsZero() && fences.allModelsResetAt.After(stateResetAt)))
		modelFenceAdvances := (mSeq > 0 && mSeq > stateResetSeq) ||
			(!mAt.IsZero() && mAt.After(stateResetAt))
		if state.Quota.Exceeded && state.Quota.Reason == "quota" && state.Quota.NextRecoverAt.After(now) {
			qSeq := modelStateQuotaRecordedSeq(state, now)
			qObs := modelStateQuotaObservedAt(state, now)
			untrackedQuota := qSeq == 0 && qObs.IsZero()
			fullFenced := hasAllModelsFence &&
				(accountGroupQuotaValuesFencedByValues(qSeq, qObs, fences.allModelsResetSeq, fences.allModelsResetAt) ||
					(stateFullFenceAdvances && untrackedQuota))
			verifyFenced := !state.quotaForceCooldownUntil.After(now) &&
				(accountGroupQuotaValuesFencedByValues(qSeq, qObs, mSeq, mAt) ||
					(modelFenceAdvances && untrackedQuota))
			if fullFenced || verifyFenced {
				if fullFenced {
					clearModelQuotaForceDeadline(state)
				}
				stripDirectModelQuota(target, state, rSeq, rAt, now)
				changed = true
			}
		} else if shadow := state.credentialQuotaShadow; shadow != nil && shadow.Quota.Exceeded && shadow.Quota.Reason == "quota" && shadow.Quota.NextRecoverAt.After(now) {
			shadowSeq := max(modelStateQuotaRecordedSeq(shadow, now), state.quotaRecordedSeq)
			shadowObs := laterTime(modelStateQuotaObservedAt(shadow, now), state.QuotaObservedAt)
			untrackedQuota := shadowSeq == 0 && shadowObs.IsZero()
			fullFenced := hasAllModelsFence &&
				(accountGroupQuotaValuesFencedByValues(shadowSeq, shadowObs, fences.allModelsResetSeq, fences.allModelsResetAt) ||
					(stateFullFenceAdvances && untrackedQuota))
			verifyFenced := !shadow.quotaForceCooldownUntil.After(now) &&
				(accountGroupQuotaValuesFencedByValues(shadowSeq, shadowObs, mSeq, mAt) ||
					(modelFenceAdvances && untrackedQuota))
			if fullFenced || verifyFenced {
				if fullFenced {
					clearModelQuotaForceDeadline(shadow)
				}
				stripWrappedShadowModelQuota(target, state, rSeq, rAt, now)
				changed = true
			}
		}
	}
	if rSeq > state.quotaResetSeq {
		state.quotaResetSeq = rSeq
		changed = true
	}
	if !rAt.IsZero() && rAt.After(state.QuotaResetFenceAt) {
		state.QuotaResetFenceAt = rAt
		changed = true
	}
	return changed
}

func applyAccountGroupRecoveryFences(target *Auth, fences accountGroupRecoveryFences, now time.Time) bool {
	if target == nil {
		return false
	}
	fullFenceAdvances := accountGroupFullFenceAdvances(target, fences)
	changed := applyAccountGroupAuthRecoveryFences(target, fences, fullFenceAdvances, now)
	hasAllModelsFence := fences.allModelsResetSeq > 0 || !fences.allModelsResetAt.IsZero()
	if len(fences.modelNames) == 0 && (!hasAllModelsFence || len(target.ModelStates) == 0) {
		return changed
	}
	capHint := len(fences.modelNames)
	if hasAllModelsFence {
		capHint += len(target.ModelStates)
	}
	seen := make(map[string]struct{}, capHint)
	modelKeys := make([]string, 0, capHint)
	addModelKey := func(modelKey string) {
		lookupKey := canonicalModelLookupKey(modelKey)
		if lookupKey == "" {
			return
		}
		if _, ok := seen[lookupKey]; !ok {
			seen[lookupKey] = struct{}{}
			modelKeys = append(modelKeys, modelKey)
		}
	}
	// The target's own spelling goes first so a fence reaches its existing state rather than materialising another spelling.
	if hasAllModelsFence {
		ownKeys := make([]string, 0, len(target.ModelStates))
		for modelKey, state := range target.ModelStates {
			if state != nil {
				ownKeys = append(ownKeys, modelKey)
			}
		}
		sort.Strings(ownKeys)
		for _, modelKey := range ownKeys {
			addModelKey(modelKey)
		}
	}
	fenceKeys := make([]string, 0, len(fences.modelNames))
	for _, modelName := range fences.modelNames {
		fenceKeys = append(fenceKeys, modelName)
	}
	sort.Strings(fenceKeys)
	for _, modelName := range fenceKeys {
		addModelKey(modelName)
	}
	sort.Strings(modelKeys)
	for _, modelKey := range modelKeys {
		if applyAccountGroupModelRecoveryFence(target, modelKey, fences, true, fullFenceAdvances, now) {
			changed = true
		}
	}
	return changed
}

func applyAccountGroupRecoveryFencesForScope(target *Auth, fences accountGroupRecoveryFences, modelKey string, now time.Time) bool {
	if target == nil {
		return false
	}
	fullFenceAdvances := accountGroupFullFenceAdvances(target, fences)
	changed := applyAccountGroupAuthRecoveryFences(target, fences, fullFenceAdvances, now)
	hasAllModelsFence := fences.allModelsResetSeq > 0 || !fences.allModelsResetAt.IsZero()
	if hasAllModelsFence && len(target.ModelStates) > 0 {
		modelKeys := make([]string, 0, len(target.ModelStates))
		for key, state := range target.ModelStates {
			if key != "" && state != nil {
				modelKeys = append(modelKeys, key)
			}
		}
		sort.Strings(modelKeys)
		for _, key := range modelKeys {
			if applyAccountGroupModelRecoveryFence(target, key, fences, false, fullFenceAdvances, now) {
				changed = true
			}
		}
	}
	if modelKey != "" {
		canonKey := canonicalModelKey(modelKey)
		if canonKey != "" {
			mSeq, mAt := fences.model(canonKey)
			materialize := mSeq > 0 || !mAt.IsZero()
			if applyAccountGroupModelRecoveryFence(target, canonKey, fences, materialize, fullFenceAdvances, now) {
				changed = true
			}
		}
	}
	return changed
}

func activeModelQuotasOutside(auth *Auth, exclude []string, now time.Time) []string {
	if auth == nil || len(auth.ModelStates) == 0 {
		return nil
	}
	var models []string
	for key, state := range auth.ModelStates {
		if key == "" || state == nil || !modelStateHasActiveModelQuota(state, now) {
			continue
		}
		excluded := false
		for _, ex := range exclude {
			if ex != "" && sameCanonicalModelKey(key, ex) {
				excluded = true
				break
			}
		}
		if !excluded {
			models = append(models, key)
		}
	}
	return models
}

func hasClearedActiveModelQuota(auth *Auth, priorModels []string, now time.Time) bool {
	if auth == nil || len(priorModels) == 0 {
		return false
	}
	for _, key := range priorModels {
		if !modelStateHasActiveModelQuota(existingModelState(auth, key), now) {
			return true
		}
	}
	return false
}

func accountGroupQuotaFencedByRecoveryFences(fences accountGroupRecoveryFences, modelKey string, credentialScope bool, recordedSeq uint64, observedAt time.Time) bool {
	if accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, fences.allModelsResetSeq, fences.allModelsResetAt) {
		return true
	}
	if credentialScope || modelKey == "" {
		if accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, fences.credResetSeq, fences.credResetAt) {
			return true
		}
	}
	if modelKey != "" {
		if mSeq, mAt := fences.model(modelKey); accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, mSeq, mAt) {
			return true
		}
	}
	return false
}

func (m *Manager) collectAccountGroupRecoveryFencesLocked(target *Auth, group string) accountGroupRecoveryFences {
	if m == nil || target == nil || group == "" {
		return accountGroupRecoveryFences{}
	}
	var peers []*Auth
	for id, peer := range m.auths {
		if id == target.ID || peer == nil || accountGroupKey(peer) != group || m.cooldownDisabledForAuth(peer) {
			continue
		}
		peers = append(peers, peer)
	}
	return collectAccountGroupRecoveryFences(target, peers, m.accountGroupQuotas[group])
}

func peerCredentialQuotaFencedByGroup(peer *Auth, groupFences accountGroupRecoveryFences, recordedSeq uint64, observedAt, now time.Time) bool {
	if peer == nil {
		return false
	}
	hasAllModelsFence := groupFences.allModelsResetSeq > 0 || !groupFences.allModelsResetAt.IsZero()
	untracked := recordedSeq == 0 && observedAt.IsZero()
	fullFenceAdvances := accountGroupFullFenceAdvances(peer, groupFences)
	if hasAllModelsFence &&
		(accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, groupFences.allModelsResetSeq, groupFences.allModelsResetAt) ||
			(fullFenceAdvances && untracked)) {
		return true
	}
	targetCredResetSeq := max(peer.quotaResetSeq, peer.fullQuotaResetSeq)
	targetCredResetAt := laterTime(peer.QuotaResetAt, peer.FullQuotaResetAt)
	credFenceAdvances := (groupFences.credResetSeq > 0 && groupFences.credResetSeq > targetCredResetSeq) ||
		(!groupFences.credResetAt.IsZero() && groupFences.credResetAt.After(targetCredResetAt))
	return (groupFences.credResetSeq > 0 || !groupFences.credResetAt.IsZero()) &&
		!effectiveCredQuotaForceUntil(peer).After(now) &&
		!peer.quotaForceCooldownUntil.After(now) &&
		(accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, groupFences.credResetSeq, groupFences.credResetAt) ||
			(credFenceAdvances && untracked))
}

func peerModelQuotaFencedByGroup(peer *Auth, modelKey string, groupFences accountGroupRecoveryFences, recordedSeq uint64, observedAt, now time.Time) bool {
	if peer == nil || modelKey == "" {
		return false
	}
	canonKey := canonicalModelKey(modelKey)
	if canonKey == "" {
		return false
	}
	mSeq, mAt := groupFences.model(canonKey)
	hasAllModelsFence := groupFences.allModelsResetSeq > 0 || !groupFences.allModelsResetAt.IsZero()
	if !hasAllModelsFence && mSeq == 0 && mAt.IsZero() {
		return false
	}
	var stateResetSeq uint64
	var stateResetAt time.Time
	var forceActive bool
	if state := existingModelState(peer, canonKey); state != nil {
		stateResetSeq = state.quotaResetSeq
		stateResetAt = laterTime(state.QuotaResetAt, state.QuotaResetFenceAt)
		forceActive = state.quotaForceCooldownUntil.After(now)
		if shadow := state.credentialQuotaShadow; shadow != nil {
			if shadow.quotaResetSeq > stateResetSeq {
				stateResetSeq = shadow.quotaResetSeq
			}
			stateResetAt = laterTime(stateResetAt, laterTime(shadow.QuotaResetAt, shadow.QuotaResetFenceAt))
			if state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota" {
				forceActive = shadow.quotaForceCooldownUntil.After(now)
			}
		}
	}
	untracked := recordedSeq == 0 && observedAt.IsZero()
	stateFullFenceAdvances := accountGroupFullFenceAdvances(peer, groupFences) &&
		((groupFences.allModelsResetSeq > 0 && groupFences.allModelsResetSeq > stateResetSeq) ||
			(!groupFences.allModelsResetAt.IsZero() && groupFences.allModelsResetAt.After(stateResetAt)))
	modelFenceAdvances := (mSeq > 0 && mSeq > stateResetSeq) ||
		(!mAt.IsZero() && mAt.After(stateResetAt))
	if hasAllModelsFence &&
		(accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, groupFences.allModelsResetSeq, groupFences.allModelsResetAt) ||
			(stateFullFenceAdvances && untracked)) {
		return true
	}
	return !forceActive &&
		(accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, mSeq, mAt) ||
			(modelFenceAdvances && untracked))
}

// accountGroupQuotaSourceFenced reports whether source's quota predates a recovery fence of its account group, judged against source's own reset watermarks so that unsequenced quotas are covered.
func accountGroupQuotaSourceFenced(source *Auth, modelKey string, credentialScope bool, groupFences accountGroupRecoveryFences, recordedSeq uint64, observedAt, now time.Time) bool {
	if credentialScope {
		return peerCredentialQuotaFencedByGroup(source, groupFences, recordedSeq, observedAt, now)
	}
	return peerModelQuotaFencedByGroup(source, modelKey, groupFences, recordedSeq, observedAt, now)
}

func copyAccountGroupPeerQuotas(target *Auth, peers []*Auth, groupState *accountGroupQuotaState, now time.Time) bool {
	if target == nil || now.IsZero() || isAuthDisabled(target) || hasUnauthorizedAuthFailure(target) {
		return false
	}
	group := AccountGroupKey(target)
	if group == "" {
		return false
	}
	allMembers := make([]*Auth, 0, len(peers)+1)
	allMembers = append(allMembers, target)
	for _, peer := range peers {
		if peer == nil || peer == target || peer.ID == target.ID || AccountGroupKey(peer) != group {
			continue
		}
		allMembers = append(allMembers, peer)
	}
	groupFences := collectAccountGroupRecoveryFencesForGroup(group, "", allMembers, groupState)
	changed := false
	for _, peer := range peers {
		if peer == nil || peer == target || peer.ID == target.ID || AccountGroupKey(peer) != group || isAuthDisabled(peer) || hasUnauthorizedAuthFailure(peer) {
			continue
		}
		if cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(peer, "", true, now); ok &&
			!peerCredentialQuotaFencedByGroup(peer, groupFences, recordedSeq, observedAt, now) {
			changed = applySiblingCredentialQuota(target, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now) || changed
		}
		if len(peer.ModelStates) == 0 {
			continue
		}
		modelKeys := make([]string, 0, len(peer.ModelStates))
		for modelKey := range peer.ModelStates {
			if modelKey != "" {
				modelKeys = append(modelKeys, modelKey)
			}
		}
		sort.Strings(modelKeys)
		for _, modelKey := range modelKeys {
			if cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(peer, modelKey, false, now); ok &&
				!peerModelQuotaFencedByGroup(peer, modelKey, groupFences, recordedSeq, observedAt, now) {
				changed = applySiblingModelQuota(target, modelKey, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now) || changed
			}
		}
	}
	return changed
}

func reconcileAccountGroupMembers(eligible, allMembers []*Auth, groupState *accountGroupQuotaState, now time.Time) map[*Auth]bool {
	changed := make(map[*Auth]bool, len(eligible))
	for _, target := range eligible {
		if target == nil || isAuthDisabled(target) || hasUnauthorizedAuthFailure(target) {
			continue
		}
		fences := collectAccountGroupRecoveryFences(target, allMembers, groupState)
		if applyAccountGroupRecoveryFences(target, fences, now) {
			changed[target] = true
		}
	}
	// A member visited early can only receive what a later member holds after its own copy, so copy until the group settles.
	for pass := 0; pass < len(eligible); pass++ {
		settled := true
		for _, target := range eligible {
			if target == nil || isAuthDisabled(target) || hasUnauthorizedAuthFailure(target) {
				continue
			}
			if copyAccountGroupPeerQuotas(target, allMembers, groupState, now) {
				changed[target] = true
				settled = false
			}
		}
		if settled {
			break
		}
	}
	for _, target := range eligible {
		if target != nil && changed[target] {
			target.UpdatedAt = now
		}
	}
	return changed
}

func inheritAccountGroupQuotaCooldowns(target *Auth, peers []*Auth, groupState *accountGroupQuotaState, now time.Time, policy CredentialResultPolicy) bool {
	if target == nil || now.IsZero() || policy.DisableCooling || isAuthDisabled(target) || hasUnauthorizedAuthFailure(target) {
		return false
	}
	group := AccountGroupKey(target)
	if group == "" {
		return false
	}
	fences := collectAccountGroupRecoveryFences(target, peers, groupState)
	changed := applyAccountGroupRecoveryFences(target, fences, now)
	if copyAccountGroupPeerQuotas(target, peers, groupState, now) {
		changed = true
	}
	if changed {
		target.UpdatedAt = now
	}
	return changed
}

// InheritAccountGroupQuotaCooldowns applies same-group peer recovery fences first so stale quota copies are not inherited, then copies any active credential-scoped or model-scoped quota cooldowns held by same-group peers onto target when a login is admitted. Disabled and terminally unauthorized targets are untouched, and policy.DisableCooling suppresses inheritance.
func InheritAccountGroupQuotaCooldowns(target *Auth, peers []*Auth, now time.Time, policy CredentialResultPolicy) bool {
	return inheritAccountGroupQuotaCooldowns(target, peers, nil, now, policy)
}

type accountGroupQuotaEntry struct {
	cooldown      QuotaState
	lastErr       *Error
	statusMessage string
	recordedSeq   uint64
	observedAt    time.Time
	resetSeq      uint64
	resetAt       time.Time
	// model is the spelling a model entry was first recorded under, used when its quota is copied onto a login.
	model string
}

type accountGroupQuotaState struct {
	credential        accountGroupQuotaEntry
	allModelsResetSeq uint64
	allModelsResetAt  time.Time
	// models is keyed by canonicalModelLookupKey, so an entry matches every case spelling of its model, as existingModelState does.
	models map[string]*accountGroupQuotaEntry
}

// modelEntry returns the retained entry for modelKey, matched case-insensitively, or nil.
func (gs *accountGroupQuotaState) modelEntry(modelKey string) *accountGroupQuotaEntry {
	if gs == nil {
		return nil
	}
	return gs.models[canonicalModelLookupKey(modelKey)]
}

// addModelEntry stores entry for modelKey, recording modelKey's canonical spelling on it, and returns it. The caller must have checked that modelEntry(modelKey) is nil.
func (gs *accountGroupQuotaState) addModelEntry(modelKey string, entry *accountGroupQuotaEntry) *accountGroupQuotaEntry {
	if gs.models == nil {
		gs.models = make(map[string]*accountGroupQuotaEntry)
	}
	entry.model = canonicalModelKey(modelKey)
	gs.models[canonicalModelLookupKey(modelKey)] = entry
	return entry
}

func (m *Manager) ensureAccountGroupQuotaStateLocked(group string) *accountGroupQuotaState {
	if m.accountGroupQuotas == nil {
		m.accountGroupQuotas = make(map[string]*accountGroupQuotaState)
	}
	gs := m.accountGroupQuotas[group]
	if gs == nil {
		gs = &accountGroupQuotaState{}
		m.accountGroupQuotas[group] = gs
	}
	return gs
}

func accountGroupQuotaValuesFencedByValues(recordedSeq uint64, observedAt time.Time, resetSeq uint64, resetAt time.Time) bool {
	if recordedSeq > 0 && resetSeq > 0 && recordedSeq <= resetSeq {
		return true
	}
	return !observedAt.IsZero() && !resetAt.IsZero() && !observedAt.After(resetAt)
}

func accountGroupQuotaValuesFencedByPeerModel(peer *Auth, modelKey string, recordedSeq uint64, observedAt time.Time) bool {
	if peer == nil || modelKey == "" {
		return false
	}
	if accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, peer.fullQuotaResetSeq, peer.FullQuotaResetAt) {
		return true
	}
	state := existingModelState(peer, modelKey)
	if state == nil {
		return false
	}
	resetSeq := state.quotaResetSeq
	resetAt := laterTime(state.QuotaResetAt, state.QuotaResetFenceAt)
	if shadow := state.credentialQuotaShadow; shadow != nil {
		if shadow.quotaResetSeq > resetSeq {
			resetSeq = shadow.quotaResetSeq
		}
		resetAt = laterTime(resetAt, laterTime(shadow.QuotaResetAt, shadow.QuotaResetFenceAt))
	}
	return accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, resetSeq, resetAt)
}

func accountGroupQuotaValuesFencedByPeer(peer *Auth, modelKey string, recordedSeq uint64, observedAt time.Time) bool {
	if peer == nil {
		return false
	}
	if accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, max(peer.quotaResetSeq, peer.fullQuotaResetSeq), laterTime(peer.QuotaResetAt, peer.FullQuotaResetAt)) {
		return true
	}
	return accountGroupQuotaValuesFencedByPeerModel(peer, modelKey, recordedSeq, observedAt)
}

func accountGroupQuotaValuesFencedByPeerForScope(peer *Auth, modelKey string, credentialScope bool, recordedSeq uint64, observedAt time.Time) bool {
	if credentialScope || modelKey == "" {
		return accountGroupQuotaValuesFencedByPeer(peer, modelKey, recordedSeq, observedAt)
	}
	return accountGroupQuotaValuesFencedByPeerModel(peer, modelKey, recordedSeq, observedAt)
}

func (m *Manager) accountGroupQuotaFencedLocked(group, modelKey string, credentialScope bool, recordedSeq uint64, observedAt time.Time) bool {
	if m == nil || group == "" {
		return false
	}
	gs := m.accountGroupQuotas[group]
	if gs == nil {
		return false
	}
	if accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, gs.allModelsResetSeq, gs.allModelsResetAt) {
		return true
	}
	if (credentialScope || modelKey == "") &&
		accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, gs.credential.resetSeq, gs.credential.resetAt) {
		return true
	}
	if modelKey != "" {
		if entry := gs.modelEntry(modelKey); entry != nil &&
			accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, entry.resetSeq, entry.resetAt) {
			return true
		}
	}
	return false
}

func (m *Manager) accountGroupQuotaForCopyLocked(group, modelKey string, credentialScope bool, recordedSeq uint64, observedAt, now time.Time) (QuotaState, *Error, string, uint64, time.Time, bool) {
	if m.accountGroupQuotaFencedLocked(group, modelKey, credentialScope, recordedSeq, observedAt) {
		return QuotaState{}, nil, "", 0, time.Time{}, false
	}
	gs := m.accountGroupQuotas[group]
	if gs == nil {
		return QuotaState{}, nil, "", 0, time.Time{}, false
	}
	var entry *accountGroupQuotaEntry
	if credentialScope || modelKey == "" {
		entry = &gs.credential
	} else {
		entry = gs.modelEntry(modelKey)
	}
	if entry == nil || !entry.cooldown.Exceeded || !entry.cooldown.NextRecoverAt.After(now) {
		return QuotaState{}, nil, "", 0, time.Time{}, false
	}
	if m.accountGroupQuotaFencedLocked(group, modelKey, credentialScope, entry.recordedSeq, entry.observedAt) {
		return QuotaState{}, nil, "", 0, time.Time{}, false
	}
	return entry.cooldown.Clone(), cloneError(entry.lastErr), entry.statusMessage, entry.recordedSeq, entry.observedAt, true
}

// quotaStrictlyOlderThanRelease reports whether a quota recorded at quotaSeq/quotaObs predates a release at releaseSeq/observedAt/startedAt. The quota survives only when a clock both carry places it at or after the release; with no shared clock it is no evidence of an observation after the release, so the release wins. A release with no watermark at all proves nothing and never wins.
func quotaStrictlyOlderThanRelease(quotaSeq uint64, quotaObs time.Time, releaseSeq uint64, observedAt, startedAt time.Time) bool {
	if releaseSeq == 0 && observedAt.IsZero() && startedAt.IsZero() {
		return false
	}
	if releaseSeq > 0 && quotaSeq > 0 && quotaSeq >= releaseSeq {
		return false
	}
	if !quotaObs.IsZero() {
		if !observedAt.IsZero() && !observedAt.After(quotaObs) {
			return false
		}
		if !startedAt.IsZero() && !startedAt.After(quotaObs) {
			return false
		}
	}
	return true
}

// quotaSharesClockWithRelease reports whether a quota and a release carry a common clock, a sequence on both or a quota time and a release time, by which they can be ordered.
func quotaSharesClockWithRelease(quotaSeq uint64, quotaObs time.Time, releaseSeq uint64, observedAt, startedAt time.Time) bool {
	return (quotaSeq > 0 && releaseSeq > 0) || (!quotaObs.IsZero() && (!observedAt.IsZero() || !startedAt.IsZero()))
}

func peerQuotaProvesNewerThanRelease(quotaSeq uint64, quotaObs time.Time, releaseSeq uint64, observedAt, startedAt time.Time, strictAfter bool) bool {
	if quotaSeq == 0 && quotaObs.IsZero() {
		return false
	}
	if strictAfter {
		if releaseSeq > 0 && quotaSeq > 0 && quotaSeq > releaseSeq {
			return true
		}
		if !observedAt.IsZero() && !quotaObs.IsZero() && quotaObs.After(observedAt) {
			return true
		}
		if !startedAt.IsZero() && !quotaObs.IsZero() && quotaObs.After(startedAt) {
			return true
		}
		return false
	}
	return !quotaStrictlyOlderThanRelease(quotaSeq, quotaObs, releaseSeq, observedAt, startedAt)
}

// accountGroupReleaseWatermarks returns the sequence and observation time a release is ordered by. A release that carries its own watermark is ordered by it alone, because the reporter's earlier reset says nothing about when this release happened; only a release with none falls back to the reset fence the reporter recorded for it.
func accountGroupReleaseWatermarks(reporter *Auth, modelKey string, credentialScope bool, executionSeq uint64, observedAt, startedAt time.Time) (uint64, time.Time) {
	if reporter == nil || executionSeq > 0 || !observedAt.IsZero() || !startedAt.IsZero() {
		return executionSeq, observedAt
	}
	if credentialScope || modelKey == "" {
		return reporter.quotaResetSeq, reporter.QuotaResetAt
	}
	reporterState := existingModelState(reporter, modelKey)
	if reporterState == nil {
		return 0, time.Time{}
	}
	releaseSeq := reporterState.quotaResetSeq
	releaseObservedAt := laterTime(reporterState.QuotaResetAt, reporterState.QuotaResetFenceAt)
	if shadow := reporterState.credentialQuotaShadow; shadow != nil {
		if releaseSeq == 0 {
			releaseSeq = shadow.quotaResetSeq
		}
		releaseObservedAt = laterTime(releaseObservedAt, laterTime(shadow.QuotaResetAt, shadow.QuotaResetFenceAt))
	}
	return releaseSeq, releaseObservedAt
}

func accountGroupQuotaSupersedesRelease(group string, reporter *Auth, peers []*Auth, groupState *accountGroupQuotaState, modelKey string, credentialScope bool, releaseSeq uint64, observedAt, startedAt, now time.Time, strictAfter bool) bool {
	if group == "" {
		return false
	}
	if !credentialScope && modelKey == "" {
		credentialScope = true
	}
	if !credentialScope {
		modelKey = canonicalModelKey(modelKey)
		if modelKey == "" {
			credentialScope = true
		}
	}
	allMembers := make([]*Auth, 0, len(peers)+1)
	seenMembers := make(map[*Auth]struct{}, len(peers)+1)
	addMember := func(member *Auth) {
		if member == nil || AccountGroupKey(member) != group {
			return
		}
		if _, seen := seenMembers[member]; seen {
			return
		}
		seenMembers[member] = struct{}{}
		allMembers = append(allMembers, member)
	}
	addMember(reporter)
	for _, peer := range peers {
		addMember(peer)
	}
	groupFences := collectAccountGroupRecoveryFencesForGroup(group, "", allMembers, groupState)
	if groupState != nil {
		var entry *accountGroupQuotaEntry
		if credentialScope {
			entry = &groupState.credential
		} else {
			entry = groupState.modelEntry(modelKey)
		}
		// A reset sweep (strictAfter) is stamped with the time it runs, not the time of the reset, so a retained quota sharing no clock with it is not shown to be older and survives.
		if entry != nil && entry.cooldown.Exceeded && entry.cooldown.NextRecoverAt.After(now) &&
			!accountGroupQuotaFencedByRecoveryFences(groupFences, modelKey, credentialScope, entry.recordedSeq, entry.observedAt) &&
			((strictAfter && !quotaSharesClockWithRelease(entry.recordedSeq, entry.observedAt, releaseSeq, observedAt, startedAt)) ||
				!quotaStrictlyOlderThanRelease(entry.recordedSeq, entry.observedAt, releaseSeq, observedAt, startedAt)) {
			return true
		}
	}
	for _, member := range allMembers {
		// A disabled model is not schedulable, but the quota observed on it is still evidence about the shared quota.
		if isAuthDisabled(member) || hasUnauthorizedAuthFailure(member) {
			continue
		}
		_, _, _, memberSeq, memberObs, ok := extractReporterQuotaCooldown(member, modelKey, credentialScope, now)
		if !ok ||
			accountGroupQuotaValuesFencedByPeerForScope(member, modelKey, credentialScope, memberSeq, memberObs) ||
			!peerQuotaProvesNewerThanRelease(memberSeq, memberObs, releaseSeq, observedAt, startedAt, strictAfter) {
			continue
		}
		if credentialScope {
			if peerCredentialQuotaFencedByGroup(member, groupFences, memberSeq, memberObs, now) {
				continue
			}
		} else if peerModelQuotaFencedByGroup(member, modelKey, groupFences, memberSeq, memberObs, now) {
			continue
		}
		return true
	}
	return false
}

func (m *Manager) accountGroupQuotaSupersedesReleaseLocked(group string, reporter *Auth, modelKey string, credentialScope bool, releaseSeq uint64, observedAt, startedAt, now time.Time, strictAfter bool) bool {
	if m == nil || group == "" {
		return false
	}
	var liveReporter *Auth
	var peers []*Auth
	for id, auth := range m.auths {
		if auth == nil || accountGroupKey(auth) != group || m.cooldownDisabledForAuth(auth) {
			continue
		}
		if reporter != nil && id == reporter.ID {
			liveReporter = auth
			continue
		}
		peers = append(peers, auth)
	}
	return accountGroupQuotaSupersedesRelease(group, liveReporter, peers, m.accountGroupQuotas[group], modelKey, credentialScope, releaseSeq, observedAt, startedAt, now, strictAfter)
}

func (m *Manager) recordAccountGroupQuotaLocked(group, modelKey string, credentialScope bool, cooldown QuotaState, lastErr *Error, statusMessage string, recordedSeq uint64, observedAt, now time.Time) {
	if !credentialScope && modelKey == "" {
		credentialScope = true
	}
	if !credentialScope {
		modelKey = canonicalModelKey(modelKey)
		if modelKey == "" {
			return
		}
	}
	if m == nil || group == "" || !cooldown.Exceeded || !cooldown.NextRecoverAt.After(now) {
		return
	}
	if m.accountGroupQuotaFencedLocked(group, modelKey, credentialScope, recordedSeq, observedAt) {
		return
	}
	gs := m.ensureAccountGroupQuotaStateLocked(group)
	var entry *accountGroupQuotaEntry
	if credentialScope {
		entry = &gs.credential
	} else {
		entry = gs.modelEntry(modelKey)
		if entry == nil {
			entry = gs.addModelEntry(modelKey, &accountGroupQuotaEntry{
				resetSeq: gs.allModelsResetSeq,
				resetAt:  gs.allModelsResetAt,
			})
		}
	}
	if entry.cooldown.Exceeded && entry.cooldown.NextRecoverAt.After(now) && !cooldown.NextRecoverAt.After(entry.cooldown.NextRecoverAt) {
		if recordedSeq > entry.recordedSeq {
			entry.recordedSeq = recordedSeq
		}
		entry.observedAt = laterTime(entry.observedAt, observedAt)
		return
	}
	// A new quota window keeps only its own provenance, even an unknown one; an expired window's sequence and time say nothing about it.
	if !entry.cooldown.Exceeded || !entry.cooldown.NextRecoverAt.After(now) {
		entry.recordedSeq = 0
		entry.observedAt = time.Time{}
	}
	entry.cooldown = cooldown.Clone()
	sanitizedErr, sanitizedMsg := sanitizeSharedQuotaError(entry.cooldown, lastErr, statusMessage)
	entry.lastErr = sanitizedErr
	entry.statusMessage = sanitizedMsg
	if recordedSeq > entry.recordedSeq {
		entry.recordedSeq = recordedSeq
	}
	entry.observedAt = laterTime(entry.observedAt, observedAt)
}

func (m *Manager) retainAuthAccountGroupQuotasLocked(auth *Auth, now time.Time) {
	if m == nil || auth == nil {
		return
	}
	group := accountGroupKey(auth)
	if group == "" {
		return
	}
	m.foldAuthAccountGroupRecoveryFencesLocked(auth)
	if isAuthDisabled(auth) || hasUnauthorizedAuthFailure(auth) || m.cooldownDisabledForAuth(auth) {
		return
	}
	if cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(auth, "", true, now); ok {
		m.recordAccountGroupQuotaLocked(group, "", true, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now)
	}
	if len(auth.ModelStates) == 0 {
		return
	}
	modelKeys := make([]string, 0, len(auth.ModelStates))
	for modelKey := range auth.ModelStates {
		if modelKey != "" {
			modelKeys = append(modelKeys, modelKey)
		}
	}
	sort.Strings(modelKeys)
	for _, modelKey := range modelKeys {
		if cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(auth, modelKey, false, now); ok {
			m.recordAccountGroupQuotaLocked(group, modelKey, false, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now)
		}
	}
}

func authHasAccountCooldownState(auth *Auth) bool {
	if auth == nil {
		return false
	}
	return auth.Unavailable ||
		auth.Quota.Exceeded ||
		!auth.NextRetryAfter.IsZero() ||
		!auth.Quota.NextRecoverAt.IsZero() ||
		!auth.QuotaObservedAt.IsZero() ||
		!auth.QuotaResetAt.IsZero() ||
		!auth.FullQuotaResetAt.IsZero() ||
		!auth.CredentialObservedAt.IsZero() ||
		!auth.forceCooldownUntil.IsZero() ||
		!auth.credentialRetryAfter.IsZero() ||
		!auth.nonQuotaCooldownUntil.IsZero() ||
		len(auth.ModelStates) > 0
}

func discardAccountGroupQuotaStateForIdentityChange(auth *Auth, now time.Time) bool {
	if auth == nil {
		return false
	}
	changed := authHasAccountCooldownState(auth) ||
		auth.LastError != nil ||
		auth.cooldownRecordedSeq != 0 ||
		auth.quotaRecordedSeq != 0 ||
		auth.nonQuotaCooldownRecordedSeq != 0 ||
		auth.availabilityRecoveredSeq != 0 ||
		auth.quotaResetSeq != 0 ||
		auth.fullQuotaResetSeq != 0 ||
		auth.cooldownExpiredSeq != 0 ||
		!auth.Quota.ObservedAt.IsZero() ||
		len(auth.Quota.Signals) > 0
	auth.Quota = QuotaState{}
	auth.QuotaObservedAt = time.Time{}
	auth.QuotaResetAt = time.Time{}
	auth.FullQuotaResetAt = time.Time{}
	auth.CredentialObservedAt = time.Time{}
	auth.cooldownRecordedSeq = 0
	auth.quotaRecordedSeq = 0
	auth.nonQuotaCooldownRecordedSeq = 0
	auth.availabilityRecoveredSeq = 0
	auth.quotaResetSeq = 0
	auth.fullQuotaResetSeq = 0
	auth.cooldownExpiredSeq = 0
	auth.forceCooldownUntil = time.Time{}
	auth.quotaForceCooldownUntil = time.Time{}
	auth.credQuotaForceUntil = time.Time{}
	auth.credentialRetryAfter = time.Time{}
	auth.authCredentialRebindUntil = time.Time{}
	auth.nonAuthCredentialRetryAfter = time.Time{}
	auth.nonAuthCredentialLastError = nil
	auth.nonAuthCredentialRebindUntil = time.Time{}
	auth.nonQuotaCooldownUntil = time.Time{}
	auth.forceCooldownSeeded = false
	if !auth.Disabled && auth.Status != StatusDisabled {
		auth.Unavailable = false
		auth.NextRetryAfter = time.Time{}
		auth.LastError = nil
		auth.StatusMessage = ""
		auth.Status = StatusActive
	} else {
		auth.Unavailable = false
		auth.NextRetryAfter = time.Time{}
		auth.LastError = nil
		if auth.StatusMessage != "" && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(auth.StatusMessage)), "disabled") {
			auth.StatusMessage = ""
		}
	}
	for modelKey, state := range auth.ModelStates {
		if state == nil || state.Status != StatusDisabled {
			delete(auth.ModelStates, modelKey)
			changed = true
			continue
		}
		resetModelStateExecutionSeqWatermarks(state)
		state.Unavailable = false
		state.Status = StatusDisabled
		state.StatusMessage = ""
		state.LastObservedAt = time.Time{}
		state.AccountEventAt = time.Time{}
		state.forceCooldownSeeded = false
		state.Quota = QuotaState{}
		state.NextRetryAfter = time.Time{}
		state.LastError = nil
		state.QuotaObservedAt = time.Time{}
		state.QuotaResetAt = time.Time{}
		state.QuotaResetFenceAt = time.Time{}
		state.NonQuota = nil
		state.forceCooldownUntil = time.Time{}
		state.quotaForceCooldownUntil = time.Time{}
		state.nonQuotaCooldownUntil = time.Time{}
		state.nonCapacityCooldownUntil = time.Time{}
		state.nonAuthNonQuotaCooldownUntil = time.Time{}
		state.nonAuthNonCapacityCooldownUntil = time.Time{}
		state.credentialQuotaShadow = nil
		state.credentialQuotaPropagated = false
		state.UpdatedAt = now
	}
	if len(auth.ModelStates) == 0 {
		auth.ModelStates = nil
	}
	return changed
}

func (m *Manager) releaseAccountGroupQuotaLocked(group, modelKey string, credentialScope bool, executionSeq, recoverySeq uint64, observedAt, startedAt, now time.Time) {
	if m == nil || group == "" || (!credentialScope && modelKey == "") {
		return
	}
	resetFence := verificationResetFenceAt(observedAt, startedAt)
	gs := m.accountGroupQuotas[group]
	if gs == nil {
		if recoverySeq == 0 && resetFence.IsZero() {
			return
		}
		gs = m.ensureAccountGroupQuotaStateLocked(group)
	}
	var entry *accountGroupQuotaEntry
	if credentialScope {
		entry = &gs.credential
	} else {
		entry = gs.modelEntry(modelKey)
		if entry == nil {
			if recoverySeq == 0 && resetFence.IsZero() {
				return
			}
			entry = gs.addModelEntry(modelKey, &accountGroupQuotaEntry{})
		}
	}
	if !observedAt.IsZero() && !entry.observedAt.IsZero() && !observedAt.After(entry.observedAt) {
		return
	}
	if !resetFence.IsZero() && !entry.resetAt.IsZero() && !resetFence.After(entry.resetAt) {
		return
	}
	if !startedAt.IsZero() && !entry.observedAt.IsZero() && !startedAt.After(entry.observedAt) {
		return
	}
	if executionSeq > 0 && entry.recordedSeq > 0 && executionSeq <= entry.recordedSeq {
		return
	}
	entry.cooldown = QuotaState{}
	entry.lastErr = nil
	entry.statusMessage = ""
	entry.recordedSeq = 0
	entry.observedAt = time.Time{}
	if recoverySeq > entry.resetSeq {
		entry.resetSeq = recoverySeq
	}
	if !resetFence.IsZero() {
		entry.resetAt = laterTime(entry.resetAt, resetFence)
	}
}

func (m *Manager) resetAccountGroupQuotaLocked(group string, resetSeq uint64, now time.Time) {
	if m == nil || group == "" {
		return
	}
	gs := m.accountGroupQuotas[group]
	if gs == nil && resetSeq == 0 && now.IsZero() {
		return
	}
	gs = m.ensureAccountGroupQuotaStateLocked(group)
	clearEntry := func(entry *accountGroupQuotaEntry) {
		if entry == nil {
			return
		}
		entry.cooldown = QuotaState{}
		entry.lastErr = nil
		entry.statusMessage = ""
		entry.recordedSeq = 0
		entry.observedAt = time.Time{}
		if resetSeq > entry.resetSeq {
			entry.resetSeq = resetSeq
		}
		if !now.IsZero() {
			entry.resetAt = laterTime(entry.resetAt, now)
		}
	}
	if resetSeq > gs.allModelsResetSeq {
		gs.allModelsResetSeq = resetSeq
	}
	if !now.IsZero() {
		gs.allModelsResetAt = laterTime(gs.allModelsResetAt, now)
	}
	clearEntry(&gs.credential)
	for _, entry := range gs.models {
		clearEntry(entry)
	}
}

func foldAccountGroupQuotaFenceWithUntracked(entry *accountGroupQuotaEntry, resetSeq uint64, resetAt time.Time, allowUntrackedClear bool) {
	if entry == nil {
		return
	}
	advances := (resetSeq > 0 && resetSeq > entry.resetSeq) || (!resetAt.IsZero() && resetAt.After(entry.resetAt))
	if resetSeq > entry.resetSeq {
		entry.resetSeq = resetSeq
	}
	if !resetAt.IsZero() {
		entry.resetAt = laterTime(entry.resetAt, resetAt)
	}
	if entry.cooldown.Exceeded &&
		((entry.recordedSeq > 0 && entry.resetSeq > 0 && entry.recordedSeq <= entry.resetSeq) ||
			(!entry.observedAt.IsZero() && !entry.resetAt.IsZero() && !entry.observedAt.After(entry.resetAt)) ||
			(allowUntrackedClear && advances && entry.recordedSeq == 0 && entry.observedAt.IsZero())) {
		entry.cooldown = QuotaState{}
		entry.lastErr = nil
		entry.statusMessage = ""
		entry.recordedSeq = 0
		entry.observedAt = time.Time{}
	}
}

func foldAccountGroupQuotaFence(entry *accountGroupQuotaEntry, resetSeq uint64, resetAt time.Time) {
	foldAccountGroupQuotaFenceWithUntracked(entry, resetSeq, resetAt, true)
}

func (m *Manager) foldAuthAccountGroupRecoveryFencesLocked(auth *Auth) {
	if m == nil || auth == nil {
		return
	}
	group := accountGroupKey(auth)
	if group == "" {
		return
	}
	if auth.quotaResetSeq > 0 || !auth.QuotaResetAt.IsZero() {
		gs := m.ensureAccountGroupQuotaStateLocked(group)
		foldAccountGroupQuotaFence(&gs.credential, auth.quotaResetSeq, auth.QuotaResetAt)
	}
	if auth.fullQuotaResetSeq > 0 || !auth.FullQuotaResetAt.IsZero() {
		gs := m.ensureAccountGroupQuotaStateLocked(group)
		allModelsAdvances := (auth.fullQuotaResetSeq > 0 && auth.fullQuotaResetSeq > gs.allModelsResetSeq) ||
			(!auth.FullQuotaResetAt.IsZero() && auth.FullQuotaResetAt.After(gs.allModelsResetAt))
		if auth.fullQuotaResetSeq > gs.allModelsResetSeq {
			gs.allModelsResetSeq = auth.fullQuotaResetSeq
		}
		if !auth.FullQuotaResetAt.IsZero() {
			gs.allModelsResetAt = laterTime(gs.allModelsResetAt, auth.FullQuotaResetAt)
		}
		foldAccountGroupQuotaFenceWithUntracked(&gs.credential, auth.fullQuotaResetSeq, auth.FullQuotaResetAt, allModelsAdvances)
		for _, entry := range gs.models {
			foldAccountGroupQuotaFenceWithUntracked(entry, auth.fullQuotaResetSeq, auth.FullQuotaResetAt, allModelsAdvances)
		}
	}
	if len(auth.ModelStates) == 0 {
		return
	}
	modelKeys := make([]string, 0, len(auth.ModelStates))
	for modelKey := range auth.ModelStates {
		if modelKey != "" {
			modelKeys = append(modelKeys, modelKey)
		}
	}
	sort.Strings(modelKeys)
	for _, rawModelKey := range modelKeys {
		state := auth.ModelStates[rawModelKey]
		if state == nil {
			continue
		}
		modelKey := canonicalModelKey(rawModelKey)
		if modelKey == "" {
			continue
		}
		resetSeq := state.quotaResetSeq
		resetAt := laterTime(state.QuotaResetAt, state.QuotaResetFenceAt)
		if shadow := state.credentialQuotaShadow; shadow != nil {
			if shadow.quotaResetSeq > resetSeq {
				resetSeq = shadow.quotaResetSeq
			}
			resetAt = laterTime(resetAt, laterTime(shadow.QuotaResetAt, shadow.QuotaResetFenceAt))
		}
		if resetSeq > 0 || !resetAt.IsZero() {
			gs := m.ensureAccountGroupQuotaStateLocked(group)
			entry := gs.modelEntry(modelKey)
			if entry == nil {
				entry = gs.addModelEntry(modelKey, &accountGroupQuotaEntry{
					resetSeq: gs.allModelsResetSeq,
					resetAt:  gs.allModelsResetAt,
				})
			}
			foldAccountGroupQuotaFence(entry, resetSeq, resetAt)
		}
	}
}

func (m *Manager) captureRemovedAuthAccountGroupQuotasLocked(auth *Auth, now time.Time) {
	if m == nil || auth == nil {
		return
	}
	group := accountGroupKey(auth)
	if group == "" {
		return
	}
	m.foldAuthAccountGroupRecoveryFencesLocked(auth)
	if isAuthDisabled(auth) || hasUnauthorizedAuthFailure(auth) || m.cooldownDisabledForAuth(auth) {
		return
	}
	if cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(auth, "", true, now); ok {
		m.recordAccountGroupQuotaLocked(group, "", true, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now)
	}
	if len(auth.ModelStates) == 0 {
		return
	}
	modelKeys := make([]string, 0, len(auth.ModelStates))
	for modelKey := range auth.ModelStates {
		if modelKey != "" {
			modelKeys = append(modelKeys, modelKey)
		}
	}
	sort.Strings(modelKeys)
	for _, modelKey := range modelKeys {
		if cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(auth, modelKey, false, now); ok {
			m.recordAccountGroupQuotaLocked(group, modelKey, false, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now)
		}
	}
}

func accountGroupQuotaEntryReleasableCredential(entry *accountGroupQuotaEntry, result Result, modelKey string, now time.Time) bool {
	if entry == nil || !entry.cooldown.Exceeded || !entry.cooldown.NextRecoverAt.After(now) {
		return false
	}
	if !((result.OperatorVerify && result.CompletedResponse) || (modelKey == "" && entry.cooldown.Reason == "quota")) {
		return false
	}
	if result.ExecutionSeq > 0 && entry.recordedSeq > 0 && result.ExecutionSeq <= entry.recordedSeq {
		return false
	}
	resetFence := verificationResetFenceAt(result.ObservedAt, result.StartedAt)
	if !result.ObservedAt.IsZero() && !entry.observedAt.IsZero() && !result.ObservedAt.After(entry.observedAt) {
		return false
	}
	if !resetFence.IsZero() && !entry.resetAt.IsZero() && !resetFence.After(entry.resetAt) {
		return false
	}
	if !result.StartedAt.IsZero() && !entry.observedAt.IsZero() && !result.StartedAt.After(entry.observedAt) {
		return false
	}
	return true
}

func accountGroupQuotaEntryReleasableModel(entry *accountGroupQuotaEntry, executionSeq uint64, observedAt, startedAt, now time.Time) bool {
	if entry == nil || !entry.cooldown.Exceeded || !entry.cooldown.NextRecoverAt.After(now) {
		return false
	}
	if executionSeq > 0 && entry.recordedSeq > 0 && executionSeq <= entry.recordedSeq {
		return false
	}
	resetFence := verificationResetFenceAt(observedAt, startedAt)
	if !observedAt.IsZero() && !entry.observedAt.IsZero() && !observedAt.After(entry.observedAt) {
		return false
	}
	if !resetFence.IsZero() && !entry.resetAt.IsZero() && !resetFence.After(entry.resetAt) {
		return false
	}
	if !startedAt.IsZero() && !entry.observedAt.IsZero() && !startedAt.After(entry.observedAt) {
		return false
	}
	return true
}

func (m *Manager) applyRetainedAccountGroupQuotasLocked(target *Auth, group string, now time.Time) bool {
	if m == nil {
		return false
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	return m.applyRetainedAccountGroupQuotasWithConfigLocked(target, group, cfg, now)
}

func (m *Manager) applyRetainedAccountGroupQuotasWithConfigLocked(target *Auth, group string, cfg *internalconfig.Config, now time.Time) bool {
	if m == nil || target == nil || group == "" || isAuthDisabled(target) || hasUnauthorizedAuthFailure(target) || quotaCooldownDisabledForAuthWithConfig(target, cfg) {
		return false
	}
	gs := m.accountGroupQuotas[group]
	if gs == nil {
		return false
	}
	m.foldAuthAccountGroupRecoveryFencesLocked(target)
	changed := false
	if gs.credential.cooldown.Exceeded && gs.credential.cooldown.NextRecoverAt.After(now) &&
		!m.accountGroupQuotaFencedLocked(group, "", true, gs.credential.recordedSeq, gs.credential.observedAt) {
		changed = applySiblingCredentialQuota(target, gs.credential.cooldown, gs.credential.lastErr, gs.credential.statusMessage, gs.credential.recordedSeq, gs.credential.observedAt, now) || changed
	}
	if len(gs.models) > 0 {
		modelKeys := make([]string, 0, len(gs.models))
		for modelKey := range gs.models {
			if modelKey != "" {
				modelKeys = append(modelKeys, modelKey)
			}
		}
		sort.Strings(modelKeys)
		for _, modelKey := range modelKeys {
			entry := gs.models[modelKey]
			if entry == nil || !entry.cooldown.Exceeded || !entry.cooldown.NextRecoverAt.After(now) ||
				m.accountGroupQuotaFencedLocked(group, entry.model, false, entry.recordedSeq, entry.observedAt) {
				continue
			}
			changed = applySiblingModelQuota(target, entry.model, entry.cooldown, entry.lastErr, entry.statusMessage, entry.recordedSeq, entry.observedAt, now) || changed
		}
	}
	if changed {
		target.UpdatedAt = now
	}
	return changed
}

// inheritAccountGroupCooldownsLocked reconciles active group cooldowns onto a newly registered or updated login while holding m.mu.
func (m *Manager) inheritAccountGroupCooldownsLocked(target *Auth, now time.Time) bool {
	if m == nil || target == nil || AccountGroupKey(target) == "" || isAuthDisabled(target) ||
		hasUnauthorizedAuthFailure(target) || m.cooldownDisabledForAuth(target) {
		return false
	}
	group := AccountGroupKey(target)
	var peers []*Auth
	for id, peer := range m.auths {
		if id == target.ID || peer == nil || AccountGroupKey(peer) != group || m.cooldownDisabledForAuth(peer) {
			continue
		}
		peers = append(peers, peer)
	}
	if len(peers) == 0 && m.accountGroupQuotas[group] == nil {
		return false
	}
	if m.accountGroupQuotas[group] != nil {
		m.foldAuthAccountGroupRecoveryFencesLocked(target)
		for _, peer := range peers {
			m.foldAuthAccountGroupRecoveryFencesLocked(peer)
		}
	}
	changed := inheritAccountGroupQuotaCooldowns(target, peers, m.accountGroupQuotas[group], now, CredentialResultPolicy{})
	if m.applyRetainedAccountGroupQuotasLocked(target, group, now) {
		changed = true
	}
	return changed
}

// reconcileAccountGroupCooldownsLocked propagates active credential-wide and model-scoped quota cooldowns across every eligible loaded member of each account group while holding m.mu, returning the auths whose state changed.
func (m *Manager) reconcileAccountGroupCooldownsLocked(now time.Time) []*Auth {
	if m == nil {
		return nil
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	return m.reconcileAccountGroupCooldownsWithConfigLocked(cfg, now)
}

func (m *Manager) reconcileAccountGroupCooldownsWithConfigLocked(cfg *internalconfig.Config, now time.Time) []*Auth {
	if m == nil || (len(m.auths) < 2 && len(m.accountGroupQuotas) == 0) {
		return nil
	}
	groups := make(map[string][]*Auth)
	allPeersByGroup := make(map[string][]*Auth)
	for _, auth := range m.auths {
		if auth == nil || quotaCooldownDisabledForAuthWithConfig(auth, cfg) {
			continue
		}
		group := AccountGroupKey(auth)
		if group == "" {
			continue
		}
		allPeersByGroup[group] = append(allPeersByGroup[group], auth)
		if isAuthDisabled(auth) {
			continue
		}
		groups[group] = append(groups[group], auth)
	}
	if len(groups) == 0 {
		return nil
	}
	groupKeys := make([]string, 0, len(groups))
	for group, members := range groups {
		if len(members) >= 2 || len(allPeersByGroup[group]) >= 2 || m.accountGroupQuotas[group] != nil {
			groupKeys = append(groupKeys, group)
		}
	}
	sort.Strings(groupKeys)
	var changed []*Auth
	for _, group := range groupKeys {
		members := groups[group]
		allPeers := allPeersByGroup[group]
		if m.accountGroupQuotas[group] != nil {
			for _, peer := range allPeers {
				m.foldAuthAccountGroupRecoveryFencesLocked(peer)
			}
		}
		gs := m.accountGroupQuotas[group]
		sort.Slice(members, func(i, j int) bool { return members[i].ID < members[j].ID })
		changedSet := reconcileAccountGroupMembers(members, allPeers, gs, now)
		for _, target := range members {
			if m.applyRetainedAccountGroupQuotasWithConfigLocked(target, group, cfg, now) {
				changedSet[target] = true
			}
			if changedSet[target] {
				changed = append(changed, target)
			}
		}
	}
	return changed
}

// ReconcileAccountGroupQuotaCooldowns reconciles recovery fences and active credential-wide and model-scoped quota cooldowns across member and eligible same-group peers without requiring a Manager.
func ReconcileAccountGroupQuotaCooldowns(member *Auth, peers []*Auth, now time.Time, policy CredentialResultPolicy) (memberChanged bool, changedPeers []*Auth) {
	if member == nil || now.IsZero() || policy.DisableCooling {
		return false, nil
	}
	group := AccountGroupKey(member)
	if group == "" {
		return false, nil
	}
	allMembers := make([]*Auth, 0, len(peers)+1)
	allMembers = append(allMembers, member)
	eligible := make([]*Auth, 0, len(peers)+1)
	if !isAuthDisabled(member) && !hasUnauthorizedAuthFailure(member) {
		eligible = append(eligible, member)
	}
	uniquePeers := make([]*Auth, 0, len(peers))
	processedPeers := make(map[*Auth]struct{}, len(peers))
	for _, peer := range peers {
		if peer == nil || peer == member || peer.ID == member.ID || AccountGroupKey(peer) != group {
			continue
		}
		allMembers = append(allMembers, peer)
		if isAuthDisabled(peer) || hasUnauthorizedAuthFailure(peer) {
			continue
		}
		if _, dup := processedPeers[peer]; dup {
			continue
		}
		processedPeers[peer] = struct{}{}
		eligible = append(eligible, peer)
		uniquePeers = append(uniquePeers, peer)
	}
	changedSet := reconcileAccountGroupMembers(eligible, allMembers, nil, now)
	memberChanged = changedSet[member]
	for _, peer := range uniquePeers {
		if changedSet[peer] {
			changedPeers = append(changedPeers, peer)
		}
	}
	return memberChanged, changedPeers
}

// propagateAccountGroupActiveQuotas mirrors any active credential-wide or model-scoped quota held by reporter onto same-group siblings. It must be called without the manager or any auth mutation lock held.
func (m *Manager) propagateAccountGroupActiveQuotas(ctx context.Context, reporter *Auth) {
	if m == nil || reporter == nil || accountGroupKey(reporter) == "" || isAuthDisabled(reporter) ||
		hasUnauthorizedAuthFailure(reporter) || m.cooldownDisabledForAuth(reporter) {
		return
	}
	now := time.Now()
	if _, _, _, _, _, ok := extractReporterQuotaCooldown(reporter, "", true, now); ok {
		m.coolAccountGroupSiblings(ctx, reporter, "", "", true)
	}
	if len(reporter.ModelStates) == 0 {
		return
	}
	modelKeys := make([]string, 0, len(reporter.ModelStates))
	for modelKey := range reporter.ModelStates {
		if modelKey != "" {
			modelKeys = append(modelKeys, modelKey)
		}
	}
	sort.Strings(modelKeys)
	for _, modelKey := range modelKeys {
		if _, _, _, _, _, ok := extractReporterQuotaCooldown(reporter, modelKey, false, now); ok {
			m.coolAccountGroupSiblings(ctx, reporter, modelKey, "", false)
		}
	}
}

// ApplyAccountGroupQuotaCooldown mirrors an active quota cooldown from reporter onto every eligible peer in the same account group without requiring a Manager. Disabled, terminally unauthorized, self, and other-group peers are skipped, and no peers change when policy.DisableCooling is true.
func ApplyAccountGroupQuotaCooldown(reporter *Auth, peers []*Auth, model string, credentialScope bool, now time.Time, policy CredentialResultPolicy) []*Auth {
	group := AccountGroupKey(reporter)
	if group == "" || now.IsZero() || policy.DisableCooling {
		return nil
	}
	modelKey := canonicalModelKey(model)
	if !credentialScope && modelKey == "" {
		credentialScope = true
	}
	cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(reporter, modelKey, credentialScope, now)
	if !ok {
		return nil
	}
	if accountGroupQuotaValuesFencedByPeerForScope(reporter, modelKey, credentialScope, recordedSeq, observedAt) {
		return nil
	}
	for _, peer := range peers {
		if peer == nil || peer == reporter || peer.ID == reporter.ID || AccountGroupKey(peer) != group {
			continue
		}
		if accountGroupQuotaValuesFencedByPeerForScope(peer, modelKey, credentialScope, recordedSeq, observedAt) {
			return nil
		}
	}
	allMembers := make([]*Auth, 0, len(peers)+1)
	allMembers = append(allMembers, reporter)
	for _, peer := range peers {
		if peer == nil || peer == reporter || peer.ID == reporter.ID || AccountGroupKey(peer) != group {
			continue
		}
		allMembers = append(allMembers, peer)
	}
	// The reporter may not have been reached by a peer's reset yet, so fence its quota against the whole group before copying it.
	groupFences := collectAccountGroupRecoveryFencesForGroup(group, "", allMembers, nil)
	if accountGroupQuotaSourceFenced(reporter, modelKey, credentialScope, groupFences, recordedSeq, observedAt, now) {
		return nil
	}
	var changed []*Auth
	for _, peer := range peers {
		if peer == nil || peer == reporter || peer.ID == reporter.ID || AccountGroupKey(peer) != group ||
			isAuthDisabled(peer) || hasUnauthorizedAuthFailure(peer) {
			continue
		}
		fences := collectAccountGroupRecoveryFences(peer, allMembers, nil)
		fencesChanged := applyAccountGroupRecoveryFencesForScope(peer, fences, modelKey, now)
		var updated bool
		if credentialScope {
			updated = applySiblingCredentialQuota(peer, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now)
		} else {
			updated = applySiblingModelQuota(peer, modelKey, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now)
		}
		if fencesChanged || updated {
			peer.UpdatedAt = now
			changed = append(changed, peer)
		}
	}
	return changed
}

// ApplyAccountGroupQuotaRelease mirrors a verified quota release from reporter onto every eligible peer in the same account group without requiring a Manager. Independent per-login failures and newer cooldowns fenced by executionSeq, observedAt, or startedAt are preserved.
func ApplyAccountGroupQuotaRelease(reporter *Auth, peers []*Auth, model string, credentialScope bool, executionSeq uint64, observedAt, startedAt, now time.Time, policy CredentialResultPolicy) []*Auth {
	group := AccountGroupKey(reporter)
	if group == "" || now.IsZero() || policy.DisableCooling {
		return nil
	}
	modelKey := canonicalModelKey(model)
	if !credentialScope && modelKey == "" {
		return nil
	}
	releaseSeq, releaseObservedAt := accountGroupReleaseWatermarks(reporter, modelKey, credentialScope, executionSeq, observedAt, startedAt)
	if accountGroupQuotaSupersedesRelease(group, reporter, peers, nil, modelKey, credentialScope, releaseSeq, releaseObservedAt, startedAt, now, false) {
		return nil
	}
	var changed []*Auth
	for _, peer := range peers {
		if peer == nil || peer == reporter || peer.ID == reporter.ID || AccountGroupKey(peer) != group ||
			isAuthDisabled(peer) || hasUnauthorizedAuthFailure(peer) {
			continue
		}
		var updated bool
		if credentialScope {
			updated = releaseSiblingCredentialQuota(peer, reporter, executionSeq, 0, observedAt, startedAt, now)
		} else {
			updated = releaseSiblingModelQuota(peer, reporter, modelKey, executionSeq, 0, observedAt, startedAt, now)
		}
		if updated {
			peer.UpdatedAt = now
			changed = append(changed, peer)
		}
	}
	return changed
}

func peerHasReleasableCredentialQuota(peer *Auth, result Result, modelKey string, now time.Time) bool {
	if peer == nil || !hasActiveAuthQuotaCooldown(peer, now) {
		return false
	}
	if !((result.OperatorVerify && result.CompletedResponse) || (modelKey == "" && peer.Quota.Reason == "quota" && len(peer.ModelStates) == 0)) {
		return false
	}
	if effectiveCredQuotaForceUntil(peer).After(now) || peer.quotaForceCooldownUntil.After(now) {
		return false
	}
	if peerRecordedSeq := authQuotaRecordedSeq(peer, now); result.ExecutionSeq > 0 && peerRecordedSeq > 0 && result.ExecutionSeq <= peerRecordedSeq {
		return false
	}
	peerQuotaObserved := authQuotaObservedAt(peer, now)
	resetFence := verificationResetFenceAt(result.ObservedAt, result.StartedAt)
	if !result.ObservedAt.IsZero() && !peerQuotaObserved.IsZero() && !result.ObservedAt.After(peerQuotaObserved) {
		return false
	}
	if !resetFence.IsZero() && !peer.QuotaResetAt.IsZero() && !resetFence.After(peer.QuotaResetAt) {
		return false
	}
	if !result.StartedAt.IsZero() && !peerQuotaObserved.IsZero() && !result.StartedAt.After(peerQuotaObserved) {
		return false
	}
	return true
}

// isModelQuotaOwnedByCredential reports whether the model quota on auth only mirrors its live credential_quota, which nothing short of releasing the credential quota may clear.
func isModelQuotaOwnedByCredential(auth *Auth, state *ModelState, now time.Time) bool {
	return state.credentialQuotaPropagated && state.credentialQuotaShadow == nil &&
		auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)
}

func peerHasReleasableModelQuota(peer *Auth, modelKey string, executionSeq uint64, observedAt, startedAt, now time.Time) bool {
	if peer == nil || modelKey == "" {
		return false
	}
	state := existingModelState(peer, modelKey)
	if state == nil || isModelQuotaOwnedByCredential(peer, state, now) {
		return false
	}
	peerQuotaObserved := modelStateQuotaObservedAt(state, now)
	peerResetAt := laterTime(state.QuotaResetAt, state.QuotaResetFenceAt)
	if shadow := state.credentialQuotaShadow; shadow != nil {
		peerQuotaObserved = laterTime(peerQuotaObserved, modelStateQuotaObservedAt(shadow, now))
		peerResetAt = laterTime(peerResetAt, laterTime(shadow.QuotaResetAt, shadow.QuotaResetFenceAt))
	}
	resetFence := verificationResetFenceAt(observedAt, startedAt)
	if !observedAt.IsZero() && !peerQuotaObserved.IsZero() && !observedAt.After(peerQuotaObserved) {
		return false
	}
	if !resetFence.IsZero() && !peerResetAt.IsZero() && !resetFence.After(peerResetAt) {
		return false
	}
	if !startedAt.IsZero() && !peerQuotaObserved.IsZero() && !startedAt.After(peerQuotaObserved) {
		return false
	}
	if state.Quota.Exceeded && state.Quota.Reason == "quota" && state.Quota.NextRecoverAt.After(now) {
		if state.quotaForceCooldownUntil.After(now) {
			return false
		}
		if recordedSeq := modelStateQuotaRecordedSeq(state, now); executionSeq > 0 && recordedSeq > 0 && executionSeq <= recordedSeq {
			return false
		}
		return true
	}
	if shadow := state.credentialQuotaShadow; shadow != nil && shadow.Quota.Exceeded && shadow.Quota.Reason == "quota" && shadow.Quota.NextRecoverAt.After(now) {
		if shadow.quotaForceCooldownUntil.After(now) {
			return false
		}
		if recordedSeq := modelStateQuotaRecordedSeq(shadow, now); executionSeq > 0 && recordedSeq > 0 && executionSeq <= recordedSeq {
			return false
		}
		return true
	}
	return false
}

func hasReleasablePeerCredentialQuota(reporter *Auth, peers []*Auth, result Result, modelKey string, now time.Time) bool {
	group := AccountGroupKey(reporter)
	if group == "" {
		return false
	}
	for _, peer := range peers {
		if peer == nil || peer == reporter || peer.ID == reporter.ID || AccountGroupKey(peer) != group ||
			isAuthDisabled(peer) || hasUnauthorizedAuthFailure(peer) {
			continue
		}
		if peerHasReleasableCredentialQuota(peer, result, modelKey, now) {
			return true
		}
	}
	return false
}

func hasReleasablePeerModelQuota(reporter *Auth, peers []*Auth, modelKey string, executionSeq uint64, observedAt, startedAt, now time.Time) bool {
	group := AccountGroupKey(reporter)
	if group == "" || modelKey == "" {
		return false
	}
	for _, peer := range peers {
		if peer == nil || peer == reporter || peer.ID == reporter.ID || AccountGroupKey(peer) != group ||
			isAuthDisabled(peer) || hasUnauthorizedAuthFailure(peer) {
			continue
		}
		if peerHasReleasableModelQuota(peer, modelKey, executionSeq, observedAt, startedAt, now) {
			return true
		}
	}
	return false
}

func (m *Manager) hasReleasableAccountGroupPeerCredentialQuotaLocked(reporter *Auth, result Result, modelKey string, now time.Time) bool {
	group := accountGroupKey(reporter)
	if m == nil || group == "" {
		return false
	}
	for _, peer := range m.auths {
		if peer == nil || peer == reporter || peer.ID == reporter.ID || accountGroupKey(peer) != group ||
			isAuthDisabled(peer) || hasUnauthorizedAuthFailure(peer) || m.cooldownDisabledForAuth(peer) {
			continue
		}
		if peerHasReleasableCredentialQuota(peer, result, modelKey, now) {
			return true
		}
	}
	if gs := m.accountGroupQuotas[group]; gs != nil && accountGroupQuotaEntryReleasableCredential(&gs.credential, result, modelKey, now) {
		return true
	}
	return false
}

func (m *Manager) hasReleasableAccountGroupPeerModelQuotaLocked(reporter *Auth, modelKey string, executionSeq uint64, observedAt, startedAt, now time.Time) bool {
	group := accountGroupKey(reporter)
	if m == nil || group == "" || modelKey == "" {
		return false
	}
	for _, peer := range m.auths {
		if peer == nil || peer == reporter || peer.ID == reporter.ID || accountGroupKey(peer) != group ||
			isAuthDisabled(peer) || hasUnauthorizedAuthFailure(peer) || m.cooldownDisabledForAuth(peer) {
			continue
		}
		if peerHasReleasableModelQuota(peer, modelKey, executionSeq, observedAt, startedAt, now) {
			return true
		}
	}
	if gs := m.accountGroupQuotas[group]; gs != nil && accountGroupQuotaEntryReleasableModel(gs.modelEntry(modelKey), executionSeq, observedAt, startedAt, now) {
		return true
	}
	return false
}

func stampAccountGroupCredentialRecoveryFence(reporter *Auth, recoverySeq uint64, observedAt, startedAt time.Time) {
	if reporter == nil {
		return
	}
	if recoverySeq > reporter.quotaResetSeq {
		reporter.quotaResetSeq = recoverySeq
	}
	if resetFence := verificationResetFenceAt(observedAt, startedAt); !resetFence.IsZero() {
		reporter.QuotaResetAt = laterTime(reporter.QuotaResetAt, resetFence)
	}
	if !observedAt.IsZero() {
		reporter.CredentialObservedAt = laterTime(reporter.CredentialObservedAt, observedAt)
	}
}

func stampAccountGroupModelRecoveryFence(reporter *Auth, modelKey string, recoverySeq uint64, observedAt, startedAt, now time.Time) {
	if reporter == nil || modelKey == "" {
		return
	}
	preserveAuthOnlyRetryBeforeModelState(reporter, now)
	promoteLegacyAuthQuotaBeforeModelState(reporter, now)
	state := ensureModelState(reporter, modelKey)
	if state.Status == StatusDisabled {
		return
	}
	if state.Status == "" {
		state.Status = StatusActive
	}
	if recoverySeq > state.quotaResetSeq {
		state.quotaResetSeq = recoverySeq
	}
	if resetFence := verificationResetFenceAt(observedAt, startedAt); !resetFence.IsZero() {
		state.QuotaResetFenceAt = laterTime(state.QuotaResetFenceAt, resetFence)
	}
}

func accountGroupQuotaResultFencedByValues(result Result, resetSeq uint64, resetAt time.Time) bool {
	if result.ExecutionSeq > 0 && resetSeq > 0 && result.ExecutionSeq <= resetSeq {
		return true
	}
	if !resetAt.IsZero() &&
		((!result.ObservedAt.IsZero() && !result.ObservedAt.After(resetAt)) ||
			(!result.StartedAt.IsZero() && !result.StartedAt.After(resetAt))) {
		return true
	}
	return false
}

func accountGroupQuotaResultFencedByRecoveryFences(fences accountGroupRecoveryFences, result Result, modelKey string) bool {
	if accountGroupQuotaResultFencedByValues(result, max(fences.credResetSeq, fences.allModelsResetSeq), laterTime(fences.credResetAt, fences.allModelsResetAt)) {
		return true
	}
	if modelKey != "" {
		if mSeq, mAt := fences.model(modelKey); accountGroupQuotaResultFencedByValues(result, mSeq, mAt) {
			return true
		}
	}
	return false
}

// prepareAccountGroupReporterForQuotaFailure checks whether a quota failure result on target is fenced by group recovery fences; if not fenced and not already stale against target, it applies the relevant group recovery fences onto target before applyCredentialResult reduces the fresh quota so obsolete pre-reset deadlines cannot be retained under the new watermark.
func prepareAccountGroupReporterForQuotaFailure(target *Auth, peers []*Auth, groupState *accountGroupQuotaState, modelKey string, result Result, now time.Time, policy CredentialResultPolicy) (fenced, changed, refreshCredScope bool) {
	if target == nil || result.Success || now.IsZero() || policy.DisableCooling ||
		isAuthDisabled(target) || hasUnauthorizedAuthFailure(target) || !isAccountGroupQuotaFailure(result) {
		return false, false, false
	}
	if AccountGroupKey(target) == "" {
		return false, false, false
	}
	fences := collectAccountGroupRecoveryFences(target, peers, groupState)
	if accountGroupQuotaResultFencedByRecoveryFences(fences, result, modelKey) {
		return true, false, false
	}
	result.Model = modelKey
	if policy.FeedbackStale(target, result, nil) ||
		isStaleExecutionForAvailability(target, existingModelState(target, modelKey), result, now, policy) {
		return false, false, false
	}
	hadCredQuota := hasActiveAuthQuotaCooldown(target, now)
	var otherActiveModels []string
	if !result.CredentialScope && (fences.allModelsResetSeq > 0 || !fences.allModelsResetAt.IsZero()) {
		otherActiveModels = activeModelQuotasOutside(target, []string{modelKey}, now)
	}
	changed = applyAccountGroupRecoveryFencesForScope(target, fences, modelKey, now)
	if changed {
		refreshCredScope = (hadCredQuota && !hasActiveAuthQuotaCooldown(target, now)) ||
			hasClearedActiveModelQuota(target, otherActiveModels, now)
	}
	return false, changed, refreshCredScope
}

func (m *Manager) prepareAccountGroupReporterForQuotaFailureLocked(target *Auth, modelKey string, result Result, now time.Time, policy CredentialResultPolicy) (fenced, changed, refreshCredScope bool) {
	if m == nil || target == nil {
		return false, false, false
	}
	group := accountGroupKey(target)
	if group == "" {
		return false, false, false
	}
	var peers []*Auth
	for id, peer := range m.auths {
		if id == target.ID || peer == nil || accountGroupKey(peer) != group || m.cooldownDisabledForAuth(peer) {
			continue
		}
		peers = append(peers, peer)
	}
	return prepareAccountGroupReporterForQuotaFailure(target, peers, m.accountGroupQuotas[group], modelKey, result, now, policy)
}

func isAccountGroupQuotaFailure(result Result) bool {
	if result.Success || shouldSkipCredentialCooldown(result.Error) || isModelSupportResultError(result.Error) {
		return false
	}
	return isQuotaCooldownResultError(result.Error)
}

func accountGroupQuotaBlocksSuccess(result Result, recordedSeq uint64, observedAt time.Time) bool {
	if result.ExecutionSeq > 0 && recordedSeq > 0 && result.ExecutionSeq <= recordedSeq {
		return true
	}
	if !observedAt.IsZero() {
		if !result.StartedAt.IsZero() && !result.StartedAt.After(observedAt) {
			return true
		}
		if !result.ObservedAt.IsZero() && !result.ObservedAt.After(observedAt) {
			return true
		}
	}
	return false
}

func syncAccountGroupQuotasForSuccess(target *Auth, peers []*Auth, groupState *accountGroupQuotaState, modelKey string, result Result, now time.Time, policy CredentialResultPolicy) (syncedCred, syncedModel, blockedCred, blockedModel bool) {
	if target == nil || !result.Success || result.SkipQuotaObservation || now.IsZero() ||
		policy.DisableCooling || isAuthDisabled(target) || hasUnauthorizedAuthFailure(target) {
		return false, false, false, false
	}
	group := AccountGroupKey(target)
	if group == "" {
		return false, false, false, false
	}
	fences := collectAccountGroupRecoveryFences(target, peers, groupState)
	credResetSeq := max(max(fences.credResetSeq, fences.allModelsResetSeq), max(target.quotaResetSeq, target.fullQuotaResetSeq))
	credResetAt := laterTime(laterTime(fences.credResetAt, fences.allModelsResetAt), laterTime(target.QuotaResetAt, target.FullQuotaResetAt))
	modelFenceSeq, modelFenceAt := fences.model(modelKey)
	modelCredResetSeq := max(max(modelFenceSeq, fences.allModelsResetSeq), target.fullQuotaResetSeq)
	modelCredResetAt := laterTime(laterTime(modelFenceAt, fences.allModelsResetAt), target.FullQuotaResetAt)
	applyCredCandidate := func(cooldown QuotaState, lastErr *Error, statusMessage string, recordedSeq uint64, observedAt time.Time) {
		if !cooldown.Exceeded || !cooldown.NextRecoverAt.After(now) {
			return
		}
		if accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, credResetSeq, credResetAt) {
			return
		}
		if !accountGroupQuotaBlocksSuccess(result, recordedSeq, observedAt) {
			return
		}
		blockedCred = true
		fencesChanged := applyAccountGroupRecoveryFencesForScope(target, fences, "", now)
		if applySiblingCredentialQuota(target, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now) || fencesChanged {
			syncedCred = true
		}
	}
	applyModelCandidate := func(cooldown QuotaState, lastErr *Error, statusMessage string, recordedSeq uint64, observedAt time.Time) {
		if modelKey == "" || !cooldown.Exceeded || !cooldown.NextRecoverAt.After(now) {
			return
		}
		if accountGroupQuotaValuesFencedByValues(recordedSeq, observedAt, modelCredResetSeq, modelCredResetAt) ||
			accountGroupQuotaValuesFencedByPeerModel(target, modelKey, recordedSeq, observedAt) {
			return
		}
		if !accountGroupQuotaBlocksSuccess(result, recordedSeq, observedAt) {
			return
		}
		blockedModel = true
		hadCredBefore := hasActiveAuthQuotaCooldown(target, now)
		otherModelsBefore := activeModelQuotasOutside(target, []string{modelKey}, now)
		fencesChanged := applyAccountGroupRecoveryFencesForScope(target, fences, modelKey, now)
		if fencesChanged && ((hadCredBefore && !hasActiveAuthQuotaCooldown(target, now)) ||
			hasClearedActiveModelQuota(target, otherModelsBefore, now)) {
			syncedCred = true
		}
		if applySiblingModelQuota(target, modelKey, cooldown, lastErr, statusMessage, recordedSeq, observedAt, now) || fencesChanged {
			syncedModel = true
		}
	}
	if groupState != nil {
		applyCredCandidate(groupState.credential.cooldown, groupState.credential.lastErr, groupState.credential.statusMessage, groupState.credential.recordedSeq, groupState.credential.observedAt)
		if modelKey != "" {
			if entry := groupState.modelEntry(modelKey); entry != nil {
				applyModelCandidate(entry.cooldown, entry.lastErr, entry.statusMessage, entry.recordedSeq, entry.observedAt)
			}
		}
	}
	for _, peer := range peers {
		if peer == nil || peer == target || peer.ID == target.ID || AccountGroupKey(peer) != group ||
			isAuthDisabled(peer) || hasUnauthorizedAuthFailure(peer) {
			continue
		}
		if cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(peer, "", true, now); ok {
			applyCredCandidate(cooldown, lastErr, statusMessage, recordedSeq, observedAt)
		}
		if modelKey != "" {
			if cooldown, lastErr, statusMessage, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(peer, modelKey, false, now); ok {
				applyModelCandidate(cooldown, lastErr, statusMessage, recordedSeq, observedAt)
			}
		}
	}
	if syncedCred || syncedModel {
		target.UpdatedAt = now
	}
	return syncedCred, syncedModel, blockedCred, blockedModel
}

func (m *Manager) syncAccountGroupQuotasForSuccessLocked(target *Auth, modelKey string, result Result, now time.Time) (syncedCred, syncedModel, blocked bool) {
	if m == nil || target == nil || !result.Success || result.SkipQuotaObservation ||
		isAuthDisabled(target) || hasUnauthorizedAuthFailure(target) || m.cooldownDisabledForAuth(target) {
		return false, false, false
	}
	group := accountGroupKey(target)
	if group == "" {
		return false, false, false
	}
	var peers []*Auth
	for id, peer := range m.auths {
		if id == target.ID || peer == nil || accountGroupKey(peer) != group || m.cooldownDisabledForAuth(peer) {
			continue
		}
		peers = append(peers, peer)
	}
	sc, sm, bc, bm := syncAccountGroupQuotasForSuccess(target, peers, m.accountGroupQuotas[group], modelKey, result, now, CredentialResultPolicy{})
	return sc, sm, bc || bm
}

// ApplyCredentialResultToAccountGroup applies result to reporter using the standalone availability rules and propagates resulting quota cooldowns or verified quota releases to eligible peers in the same account group.
func ApplyCredentialResultToAccountGroup(reporter *Auth, peers []*Auth, result Result, now time.Time, policy CredentialResultPolicy) (credentialScope bool, changedPeers []*Auth) {
	if reporter == nil || now.IsZero() {
		return false, nil
	}
	modelKey := canonicalModelKey(result.Model)
	scopedResult := result
	scopedResult.CredentialScope = policy.CredentialScopedFailure(reporter.Provider, result.Error, result.CredentialScope)
	if normalizeAccountGroupQuotaScope(reporter, modelKey, scopedResult) {
		scopedResult.CredentialScope = true
	}
	if !result.Success && !policy.DisableCooling && isAccountGroupQuotaFailure(scopedResult) {
		if fenced, _, _ := prepareAccountGroupReporterForQuotaFailure(reporter, peers, nil, modelKey, scopedResult, now, policy); fenced {
			return scopedResult.CredentialScope, nil
		}
	}
	var blockedByGroupQuota bool
	if result.Success && !result.SkipQuotaObservation && !policy.DisableCooling &&
		!isAuthDisabled(reporter) && !hasUnauthorizedAuthFailure(reporter) && AccountGroupKey(reporter) != "" {
		_, _, blockedCred, blockedModel := syncAccountGroupQuotasForSuccess(reporter, peers, nil, modelKey, result, now, policy)
		blockedByGroupQuota = blockedCred || blockedModel
	}
	if blockedByGroupQuota && result.ExecutionSeq == 0 && result.ObservedAt.IsZero() {
		return scopedResult.CredentialScope, nil
	}
	effect := applyCredentialResult(context.Background(), reporter, result, modelKey, now, nil, policy, rejectsAccessToken(result), func() uint64 { return standaloneObservationSeq(result) })
	if effect.stale {
		return effect.credentialScope, nil
	}
	if result.Success && !result.SkipQuotaObservation && !effect.retainedCooldown &&
		!policy.DisableCooling && !isAuthDisabled(reporter) && !hasUnauthorizedAuthFailure(reporter) && AccountGroupKey(reporter) != "" {
		recoverySeq := result.ExecutionSeq
		if recoverySeq == 0 {
			recoverySeq = result.ObservedSeq
		}
		if !effect.releasedCredentialQuota && !hasActiveAuthQuotaCooldown(reporter, now) &&
			hasReleasablePeerCredentialQuota(reporter, peers, result, modelKey, now) {
			stampAccountGroupCredentialRecoveryFence(reporter, recoverySeq, result.ObservedAt, result.StartedAt)
			effect.releasedCredentialQuota = true
		}
		if modelKey != "" && !effect.releasedModelQuota && !hasActiveAuthQuotaCooldown(reporter, now) {
			existing := existingModelState(reporter, modelKey)
			if (existing == nil || existing.Status != StatusDisabled) && !modelStateHasActiveModelQuota(existing, now) &&
				hasReleasablePeerModelQuota(reporter, peers, modelKey, result.ExecutionSeq, result.ObservedAt, result.StartedAt, now) {
				stampAccountGroupModelRecoveryFence(reporter, modelKey, recoverySeq, result.ObservedAt, result.StartedAt, now)
				effect.releasedModelQuota = true
			}
		}
	}
	if !result.Success && isQuotaCooldownResultError(result.Error) {
		changedPeers = ApplyAccountGroupQuotaCooldown(reporter, peers, modelKey, effect.credentialScope, now, policy)
	} else {
		var seen map[*Auth]struct{}
		appendUnique := func(updated []*Auth) {
			for _, peer := range updated {
				if peer == nil {
					continue
				}
				if seen == nil {
					seen = make(map[*Auth]struct{})
				}
				if _, ok := seen[peer]; ok {
					continue
				}
				seen[peer] = struct{}{}
				changedPeers = append(changedPeers, peer)
			}
		}
		if effect.releasedCredentialQuota {
			appendUnique(ApplyAccountGroupQuotaRelease(reporter, peers, modelKey, true, result.ExecutionSeq, result.ObservedAt, result.StartedAt, now, policy))
		}
		if effect.releasedModelQuota && modelKey != "" {
			appendUnique(ApplyAccountGroupQuotaRelease(reporter, peers, modelKey, false, result.ExecutionSeq, result.ObservedAt, result.StartedAt, now, policy))
		}
	}
	return effect.credentialScope, changedPeers
}

// coolAccountGroupSiblings copies the quota cooldown that a quota 429 just recorded on reporter to every other login of its account group, because the logins share one quota and a standby would fail the same way. A credential-scoped report cools each sibling as a whole credential; a model-scoped report (model-level cooling) cools only modelKey on each sibling. Siblings keep the reporter's reset time and backoff level, and a longer cooldown a sibling already holds is kept. Disabled, terminally unauthorised and cooling-exempt siblings are left untouched. Like the reporter, each sibling's scheduler shards for modelKey and routeModel are refreshed and its model registry projections are reapplied.
//
// It must be called without the manager or any auth mutation lock held: it takes one sibling's mutation lock at a time, so concurrent reports from two siblings cannot deadlock.
func (m *Manager) coolAccountGroupSiblings(ctx context.Context, reporter *Auth, modelKey, routeModel string, credentialScope bool) {
	if m == nil || accountGroupKey(reporter) == "" {
		return
	}
	now := time.Now()
	if !credentialScope && modelKey == "" {
		credentialScope = true
	}
	_, _, _, recordedSeq, observedAt, ok := extractReporterQuotaCooldown(reporter, modelKey, credentialScope, now)
	if !ok {
		return
	}

	var targetModels []string
	if !credentialScope {
		targetModels = []string{modelKey}
		if routeKey := canonicalModelKey(routeModel); routeKey != "" && !sameCanonicalModelKey(routeKey, modelKey) {
			targetModels = append(targetModels, routeKey)
		}
	}
	m.updateAccountGroupSiblings(ctx, reporter, now, targetModels, credentialScope, func(sibling *Auth, _ uint64) bool {
		// Revalidate and copy from the live reporter (or retained group quota after removal, account-group change, disable, cooling exemption, or unauthorized failure) under the manager lock so a stale or unsequenced 429 snapshot cannot overwrite siblings with an obsolete pre-reset deadline.
		group := accountGroupKey(reporter)
		if m.accountGroupQuotaFencedLocked(group, modelKey, credentialScope, recordedSeq, observedAt) {
			return false
		}
		var (
			copyCooldown QuotaState
			copyErr      *Error
			copyMsg      string
			copySeq      uint64
			copyObs      time.Time
			okCopy       bool
		)
		liveReporter := m.auths[reporter.ID]
		if liveReporter == nil ||
			accountGroupKey(liveReporter) != group ||
			isAuthDisabled(liveReporter) ||
			m.cooldownDisabledForAuth(liveReporter) ||
			hasUnauthorizedAuthFailure(liveReporter) ||
			(!credentialScope && isModelStateDisabled(liveReporter, modelKey)) {
			copyCooldown, copyErr, copyMsg, copySeq, copyObs, okCopy = m.accountGroupQuotaForCopyLocked(group, modelKey, credentialScope, recordedSeq, observedAt, now)
			if !okCopy {
				return false
			}
		} else if credentialScope {
			if accountGroupQuotaValuesFencedByPeer(liveReporter, modelKey, recordedSeq, observedAt) {
				return false
			}
			copyCooldown, copyErr, copyMsg, copySeq, copyObs, okCopy = extractReporterQuotaCooldown(liveReporter, modelKey, true, now)
			if !okCopy {
				return false
			}
			if m.accountGroupQuotaFencedLocked(group, modelKey, true, copySeq, copyObs) ||
				accountGroupQuotaValuesFencedByPeer(liveReporter, modelKey, copySeq, copyObs) {
				return false
			}
			if accountGroupQuotaSourceFenced(liveReporter, modelKey, true, m.collectAccountGroupRecoveryFencesLocked(liveReporter, group), copySeq, copyObs, now) {
				return false
			}
			copyCooldown = copyCooldown.Clone()
		} else {
			if accountGroupQuotaValuesFencedByPeerModel(liveReporter, modelKey, recordedSeq, observedAt) {
				return false
			}
			copyCooldown, copyErr, copyMsg, copySeq, copyObs, okCopy = extractReporterQuotaCooldown(liveReporter, modelKey, false, now)
			if !okCopy {
				return false
			}
			if m.accountGroupQuotaFencedLocked(group, modelKey, false, copySeq, copyObs) ||
				accountGroupQuotaValuesFencedByPeerModel(liveReporter, modelKey, copySeq, copyObs) ||
				accountGroupQuotaSourceFenced(liveReporter, modelKey, false, m.collectAccountGroupRecoveryFencesLocked(liveReporter, group), copySeq, copyObs, now) {
				return false
			}
			copyCooldown = copyCooldown.Clone()
		}
		fences := m.collectAccountGroupRecoveryFencesLocked(sibling, group)
		if accountGroupQuotaFencedByRecoveryFences(fences, modelKey, credentialScope, copySeq, copyObs) {
			return false
		}
		if credentialScope {
			if modelKey != "" && accountGroupQuotaValuesFencedByPeerModel(sibling, modelKey, copySeq, copyObs) {
				return false
			}
			fencesChanged := applyAccountGroupRecoveryFencesForScope(sibling, fences, modelKey, now)
			return applySiblingCredentialQuota(sibling, copyCooldown, copyErr, copyMsg, copySeq, copyObs, now) || fencesChanged
		}
		fencesChanged := applyAccountGroupRecoveryFencesForScope(sibling, fences, modelKey, now)
		return applySiblingModelQuota(sibling, modelKey, copyCooldown, copyErr, copyMsg, copySeq, copyObs, now) || fencesChanged
	})
}

// releaseAccountGroupSiblingQuota mirrors a credential_quota release on reporter, proven by a completed operator verify, to every other login of its account group: the logins share one quota, so the copies of it on the siblings are stale. A sibling whose credential_quota was recorded after the verify was dispatched (executionSeq at or below the sibling's recorded sequence, or observedAt/startedAt fenced against the sibling's quota timestamps) keeps it, as the reporter would, and a sibling under an active forced quota cooldown keeps it as well. Disabled and terminally unauthorised siblings are left untouched, and releaseCredentialQuota reinstates any independent per-login cooldown, so per-login auth failures survive.
//
// It must be called without the manager or any auth mutation lock held.
func (m *Manager) releaseAccountGroupSiblingQuota(ctx context.Context, reporter *Auth, executionSeq uint64, observedAt, startedAt time.Time) {
	if m == nil || accountGroupKey(reporter) == "" {
		return
	}
	now := time.Now()
	group := accountGroupKey(reporter)
	releaseSeq, releaseObservedAt := accountGroupReleaseWatermarks(reporter, "", true, executionSeq, observedAt, startedAt)
	m.updateAccountGroupSiblings(ctx, reporter, now, nil, true, func(sibling *Auth, seq uint64) bool {
		if m.accountGroupQuotaSupersedesReleaseLocked(group, reporter, "", true, releaseSeq, releaseObservedAt, startedAt, now, false) {
			return false
		}
		return releaseSiblingCredentialQuota(sibling, reporter, executionSeq, seq, observedAt, startedAt, now)
	})
}

// releaseAccountGroupSiblingModelQuota mirrors a model-scoped quota release on reporter, proven by a completed recovery for modelKey, to every other login of its account group. A sibling whose model quota was recorded after executionSeq, or whose quota timestamps fence observedAt/startedAt, keeps it, as does a sibling under an active forced quota cooldown. Independent per-login non-quota or force cooldowns on the model survive while only the shared quota timer is cleared.
//
// It must be called without the manager or any auth mutation lock held.
func (m *Manager) releaseAccountGroupSiblingModelQuota(ctx context.Context, reporter *Auth, modelKey, routeModel string, executionSeq uint64, observedAt, startedAt time.Time) {
	if m == nil || accountGroupKey(reporter) == "" || modelKey == "" {
		return
	}
	now := time.Now()
	group := accountGroupKey(reporter)
	releaseSeq, releaseObservedAt := accountGroupReleaseWatermarks(reporter, modelKey, false, executionSeq, observedAt, startedAt)
	targetModels := []string{modelKey}
	if routeKey := canonicalModelKey(routeModel); routeKey != "" && !sameCanonicalModelKey(routeKey, modelKey) {
		targetModels = append(targetModels, routeKey)
	}
	m.updateAccountGroupSiblings(ctx, reporter, now, targetModels, false, func(sibling *Auth, seq uint64) bool {
		if m.accountGroupQuotaSupersedesReleaseLocked(group, reporter, modelKey, false, releaseSeq, releaseObservedAt, startedAt, now, false) {
			return false
		}
		return releaseSiblingModelQuota(sibling, reporter, modelKey, executionSeq, seq, observedAt, startedAt, now)
	})
}

func wrapFreshModelStateWithActiveCredentialQuota(auth *Auth, state *ModelState, now time.Time) {
	if auth == nil || state == nil || !(auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)) {
		return
	}
	state.credentialQuotaPropagated = true
	state.AccountEventAt = now
	state.Unavailable = true
	state.Status = StatusError
	state.NextRetryAfter = auth.Quota.NextRecoverAt
	applyCooldownFields(&state.Quota, QuotaState{
		Exceeded:        true,
		Reason:          "credential_quota",
		NextRecoverAt:   auth.Quota.NextRecoverAt,
		BackoffLevel:    auth.Quota.BackoffLevel,
		cooldownSignals: auth.Quota.cooldownSignals,
	})
	if auth.quotaRecordedSeq > state.credentialQuotaWrapSeq {
		state.credentialQuotaWrapSeq = auth.quotaRecordedSeq
	}
	if auth.quotaRecordedSeq > state.cooldownRecordedSeq {
		state.cooldownRecordedSeq = auth.quotaRecordedSeq
	}
	sanitizedErr, sanitizedMsg := sanitizeSharedQuotaError(state.Quota, auth.LastError, auth.StatusMessage)
	state.LastError = sanitizedErr
	state.StatusMessage = sanitizedMsg
}

func resetSiblingQuota(sibling *Auth, models []string, resetSeq uint64, now time.Time) bool {
	return resetSiblingQuotaWithGuard(sibling, models, resetSeq, now, nil)
}

func resetSiblingQuotaWithGuard(sibling *Auth, models []string, resetSeq uint64, now time.Time, isProtected func(modelKey string, credentialScope bool) bool) bool {
	if sibling == nil || now.IsZero() {
		return false
	}
	isNewerThanReset := func(recordedSeq uint64, observedAt time.Time) bool {
		return (resetSeq > 0 && recordedSeq > resetSeq) || (!observedAt.IsZero() && observedAt.After(now))
	}
	stampModelFence := func(state *ModelState) bool {
		if state == nil {
			return false
		}
		advanced := false
		if resetSeq > state.quotaResetSeq {
			state.quotaResetSeq = resetSeq
			advanced = true
		}
		if now.After(state.QuotaResetFenceAt) {
			state.QuotaResetFenceAt = now
			advanced = true
		}
		return advanced
	}
	stampAuthFence := func() bool {
		advanced := false
		if resetSeq > sibling.quotaResetSeq {
			sibling.quotaResetSeq = resetSeq
			advanced = true
		}
		if now.After(sibling.QuotaResetAt) {
			sibling.QuotaResetAt = now
			advanced = true
		}
		return advanced
	}
	stampFullResetFence := func() bool {
		advanced := false
		if resetSeq > sibling.fullQuotaResetSeq {
			sibling.fullQuotaResetSeq = resetSeq
			advanced = true
		}
		if now.After(sibling.FullQuotaResetAt) {
			sibling.FullQuotaResetAt = now
			advanced = true
		}
		return advanced
	}
	if len(models) == 0 {
		credProtected := isProtected != nil && isProtected("", true)
		credNewer := credProtected || isNewerThanReset(authQuotaRecordedSeq(sibling, now), authQuotaObservedAt(sibling, now))
		hasNewerModel := false
		for key, state := range sibling.ModelStates {
			if state == nil {
				continue
			}
			if isProtected != nil && key != "" && isProtected(key, false) {
				hasNewerModel = true
				break
			}
			if state.credentialQuotaShadow != nil &&
				isNewerThanReset(modelStateQuotaRecordedSeq(state.credentialQuotaShadow, now), modelStateQuotaObservedAt(state.credentialQuotaShadow, now)) {
				hasNewerModel = true
				break
			}
			if isNewerThanReset(modelStateQuotaRecordedSeq(state, now), modelStateQuotaObservedAt(state, now)) {
				hasNewerModel = true
				break
			}
		}
		if !credNewer && !hasNewerModel {
			preserveAuthOnlyRetryBeforeModelState(sibling, now)
			reset := ResetCredentialQuota(sibling, nil, now)
			changed := reset.Account || len(reset.Models) > 0
			changed = stampAuthFence() || changed
			changed = stampFullResetFence() || changed
			for _, state := range sibling.ModelStates {
				changed = stampModelFence(state) || changed
			}
			return changed
		}
		changed := false
		if !credNewer {
			if sibling.Quota.Reason == "credential_quota" {
				preserveAuthOnlyRetryBeforeModelState(sibling, now)
				if ReleaseCredentialQuota(sibling, now) {
					changed = true
				}
			} else if len(sibling.ModelStates) == 0 && sibling.Quota.Reason != "cloudflare challenge" && (sibling.Quota.Exceeded || !sibling.Quota.NextRecoverAt.IsZero()) {
				preserveAuthOnlyRetryBeforeModelState(sibling, now)
				if sibling.forceCooldownUntil.Equal(sibling.quotaForceCooldownUntil) {
					sibling.forceCooldownUntil = time.Time{}
				}
				sibling.quotaForceCooldownUntil = time.Time{}
				applyCooldownFields(&sibling.Quota, QuotaState{})
				updateAggregatedAvailability(sibling, now)
				changed = true
			}
			changed = stampAuthFence() || changed
		}
		// The full reset happened even where a newer quota survives it, and later reconciles need its watermark to reject older quotas.
		changed = stampFullResetFence() || changed
		wrappedCred := sibling.Quota.Reason == "credential_quota" && sibling.Quota.NextRecoverAt.After(now)
		var targetModels []string
		for key, state := range sibling.ModelStates {
			if key == "" || state == nil {
				continue
			}
			if isProtected != nil && isProtected(key, false) {
				continue
			}
			s := state
			if wrappedCred && (state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota") {
				s = state.credentialQuotaShadow
			}
			if s == nil {
				// The state only wraps the credential quota, so a superseded reset must leave its fence alone.
				if !credProtected {
					changed = stampModelFence(state) || changed
				}
				continue
			}
			if isNewerThanReset(modelStateQuotaRecordedSeq(s, now), modelStateQuotaObservedAt(s, now)) {
				continue
			}
			targetModels = append(targetModels, key)
		}
		sort.Strings(targetModels)
		if len(targetModels) > 0 {
			reset := ResetCredentialQuota(sibling, targetModels, now)
			if reset.Account || len(reset.Models) > 0 {
				changed = true
			}
			for _, key := range targetModels {
				changed = stampModelFence(sibling.ModelStates[key]) || changed
			}
		}
		return changed
	}
	var resolved []string
	var missingCanonical []string
	for _, model := range models {
		keys := resolveAuthModelKeys(sibling, model, sibling.ModelStates, identityModelState)
		resetKeys := keys.ResetKeys()
		resolved = append(resolved, resetKeys...)
		hasExisting := false
		for _, key := range resetKeys {
			if key != "" && sibling.ModelStates[key] != nil {
				hasExisting = true
				break
			}
		}
		if !hasExisting && keys.Canonical != "" {
			missingCanonical = append(missingCanonical, keys.Canonical)
		}
	}
	resolved = dedupeStrings(resolved)
	missingCanonical = dedupeStrings(missingCanonical)
	wrappedCred := sibling.Quota.Reason == "credential_quota" && sibling.Quota.NextRecoverAt.After(now)
	changed := false
	var eligible []string
	for _, key := range resolved {
		if key == "" {
			continue
		}
		state := sibling.ModelStates[key]
		if state == nil {
			continue
		}
		if isProtected != nil && isProtected(key, false) {
			continue
		}
		s := state
		if wrappedCred && (state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota") {
			s = state.credentialQuotaShadow
		}
		if s == nil {
			changed = stampModelFence(state) || changed
			continue
		}
		if isNewerThanReset(modelStateQuotaRecordedSeq(s, now), modelStateQuotaObservedAt(s, now)) {
			continue
		}
		eligible = append(eligible, key)
	}
	if len(eligible) > 0 {
		reset := ResetCredentialQuota(sibling, eligible, now)
		if reset.Account || len(reset.Models) > 0 {
			changed = true
		}
		for _, key := range eligible {
			changed = stampModelFence(sibling.ModelStates[key]) || changed
		}
	}
	if len(missingCanonical) > 0 {
		preserveAuthOnlyRetryBeforeModelState(sibling, now)
		promoteLegacyAuthQuotaBeforeModelState(sibling, now)
		wrappedCred = sibling.Quota.Reason == "credential_quota" && sibling.Quota.NextRecoverAt.After(now)
		for _, key := range missingCanonical {
			state := ensureModelState(sibling, key)
			if state == nil {
				continue
			}
			state.Status = StatusActive
			if wrappedCred {
				wrapFreshModelStateWithActiveCredentialQuota(sibling, state, now)
			}
			changed = stampModelFence(state) || changed
		}
	}
	return changed
}

// ResetAccountGroupCredentialQuota clears quota on target and every eligible same-group peer without requiring a Manager. When resetSeq is non-zero, it also stamps the sequence reset fence on target and every eligible peer so pre-reset quota failures at or below resetSeq cannot re-cool the account. Independent per-login failures are preserved, and disabled or terminally unauthorized peers are untouched.
func ResetAccountGroupCredentialQuota(target *Auth, peers []*Auth, models []string, resetSeq uint64, now time.Time) (CredentialQuotaReset, []*Auth) {
	reset := ResetCredentialQuota(target, models, now)
	if target == nil || now.IsZero() {
		return reset, nil
	}
	targetFenceChanged := false
	if len(models) == 0 {
		if resetSeq > target.quotaResetSeq {
			target.quotaResetSeq = resetSeq
			targetFenceChanged = true
		}
		if resetSeq > target.fullQuotaResetSeq {
			target.fullQuotaResetSeq = resetSeq
			targetFenceChanged = true
		}
		if now.After(target.QuotaResetAt) {
			target.QuotaResetAt = now
			targetFenceChanged = true
		}
		if now.After(target.FullQuotaResetAt) {
			target.FullQuotaResetAt = now
			targetFenceChanged = true
		}
		for _, state := range target.ModelStates {
			if state == nil {
				continue
			}
			if resetSeq > state.quotaResetSeq {
				state.quotaResetSeq = resetSeq
				targetFenceChanged = true
			}
			if now.After(state.QuotaResetFenceAt) {
				state.QuotaResetFenceAt = now
				targetFenceChanged = true
			}
		}
	} else {
		for _, model := range models {
			keys := resolveAuthModelKeys(target, model, target.ModelStates, identityModelState)
			resetKeys := keys.ResetKeys()
			hasExisting := false
			for _, key := range resetKeys {
				if state := target.ModelStates[key]; state != nil {
					hasExisting = true
					if resetSeq > state.quotaResetSeq {
						state.quotaResetSeq = resetSeq
						targetFenceChanged = true
					}
					if now.After(state.QuotaResetFenceAt) {
						state.QuotaResetFenceAt = now
						targetFenceChanged = true
					}
				}
			}
			if !hasExisting && keys.Canonical != "" {
				preserveAuthOnlyRetryBeforeModelState(target, now)
				promoteLegacyAuthQuotaBeforeModelState(target, now)
				wrappedCred := target.Quota.Reason == "credential_quota" && target.Quota.NextRecoverAt.After(now)
				state := ensureModelState(target, keys.Canonical)
				if state != nil {
					state.Status = StatusActive
					if resetSeq > state.quotaResetSeq {
						state.quotaResetSeq = resetSeq
					}
					state.QuotaResetFenceAt = now
					if wrappedCred {
						wrapFreshModelStateWithActiveCredentialQuota(target, state, now)
					}
					targetFenceChanged = true
				}
			}
		}
	}
	if targetFenceChanged {
		target.UpdatedAt = now
	}
	group := AccountGroupKey(target)
	if group == "" {
		return reset, nil
	}
	var changedPeers []*Auth
	for _, peer := range peers {
		if peer == nil || peer == target || peer.ID == target.ID || AccountGroupKey(peer) != group ||
			isAuthDisabled(peer) || hasUnauthorizedAuthFailure(peer) {
			continue
		}
		if resetSiblingQuotaWithGuard(peer, models, resetSeq, now, func(modelKey string, credentialScope bool) bool {
			return accountGroupQuotaSupersedesRelease(group, target, peers, nil, modelKey, credentialScope, resetSeq, now, time.Time{}, now, true)
		}) {
			peer.UpdatedAt = now
			changedPeers = append(changedPeers, peer)
		}
	}
	return reset, changedPeers
}

// resetAccountGroupSiblingQuotas clears pre-reset quota layers from every eligible same-group sibling while preserving independent per-login failures and any post-reset quota recorded after resetSeq or now.
//
// It must be called without the manager or any auth mutation lock held.
func (m *Manager) resetAccountGroupSiblingQuotas(ctx context.Context, reporter *Auth, resetSeq uint64, now time.Time) {
	if m == nil || accountGroupKey(reporter) == "" {
		return
	}
	group := accountGroupKey(reporter)
	checkNow := time.Now()
	if now.After(checkNow) {
		checkNow = now
	}
	m.updateAccountGroupSiblings(ctx, reporter, now, nil, true, func(sibling *Auth, _ uint64) bool {
		return resetSiblingQuotaWithGuard(sibling, nil, resetSeq, now, func(modelKey string, credentialScope bool) bool {
			return m.accountGroupQuotaSupersedesReleaseLocked(group, reporter, modelKey, credentialScope, resetSeq, now, time.Time{}, checkNow, true)
		})
	})
}

// updateAccountGroupSiblings applies apply to every other login of reporter's account group that
// is not disabled, terminally unauthorised or exempt from cooling, holding that sibling's mutation
// lock and the manager lock; seq is the current execution sequence. For each sibling apply
// changed, it persists the sibling and, after releasing the locks, refreshes the sibling's
// scheduler shards (targetModels, or the whole credential when credentialScope is true), persists
// changed cooldown state and reapplies the sibling's model registry projections.
//
// It must be called without the manager or any auth mutation lock held: it takes one sibling's
// mutation lock at a time, so concurrent reports from two siblings cannot deadlock.
func (m *Manager) updateAccountGroupSiblings(ctx context.Context, reporter *Auth, now time.Time, targetModels []string, credentialScope bool, apply func(sibling *Auth, seq uint64) bool) {
	group := accountGroupKey(reporter)
	m.mu.RLock()
	siblingIDs := make([]string, 0)
	for id, auth := range m.auths {
		if id != reporter.ID && accountGroupKey(auth) == group {
			siblingIDs = append(siblingIDs, id)
		}
	}
	m.mu.RUnlock()

	for _, id := range siblingIDs {
		release := m.lockAuthMutation(id)
		m.mu.Lock()
		sibling := m.auths[id]
		if sibling == nil || accountGroupKey(sibling) != group || isAuthDisabled(sibling) ||
			hasUnauthorizedAuthFailure(sibling) || m.cooldownDisabledForAuth(sibling) {
			m.mu.Unlock()
			release()
			continue
		}
		var recordsBefore []CooldownStateRecord
		if m.cooldownStore != nil {
			recordsBefore = m.cooldownStateRecordsForAuthLocked(sibling, now)
		}
		hadCredQuota := hasActiveAuthQuotaCooldown(sibling, now)
		var otherActiveModels []string
		if !credentialScope {
			otherActiveModels = activeModelQuotasOutside(sibling, targetModels, now)
		}
		if !apply(sibling, m.currentExecutionSeq()) {
			m.mu.Unlock()
			release()
			continue
		}
		refreshCredScope := credentialScope ||
			(hadCredQuota && !hasActiveAuthQuotaCooldown(sibling, now)) ||
			hasClearedActiveModelQuota(sibling, otherActiveModels, now)
		sibling.Generation++
		sibling.UpdatedAt = now
		_ = m.persistLocked(ctx, sibling)
		snapshot := sibling.Clone()
		cooldownChanged := m.cooldownStore != nil && !cooldownStateRecordsEqual(recordsBefore, m.cooldownStateRecordsForAuthLocked(sibling, now))
		m.mu.Unlock()
		release()

		if m.scheduler != nil {
			m.scheduler.upsertAuthResult(snapshot, targetModels, refreshCredScope)
		}
		if cooldownChanged {
			m.persistCooldownStates(context.Background())
		}
		if !m.applyAuthRegistryProjections(snapshot, now) {
			m.scheduleAuthRegistryProjectionResync(snapshot)
		}
	}
}

// applySiblingCredentialQuota cools sibling as a whole credential until cooldown.NextRecoverAt and reports whether anything changed. The caller holds the manager lock.
func applySiblingCredentialQuota(sibling *Auth, cooldown QuotaState, lastErr *Error, statusMessage string, seq uint64, observedAt, now time.Time) bool {
	credResetSeq := max(sibling.quotaResetSeq, sibling.fullQuotaResetSeq)
	if seq > 0 && credResetSeq > 0 && seq <= credResetSeq {
		return false
	}
	prevActive := sibling.Quota.Exceeded && sibling.Quota.Reason == "credential_quota" && sibling.Quota.NextRecoverAt.After(now)
	prevAuthQuotaActive := hasActiveAuthQuotaCooldown(sibling, now)
	prevRecoverAt := sibling.Quota.NextRecoverAt
	credResetAt := laterTime(sibling.QuotaResetAt, sibling.FullQuotaResetAt)
	if !observedAt.IsZero() && !credResetAt.IsZero() && !observedAt.After(credResetAt) {
		return false
	}
	if sibling.nonQuotaCooldownRecordedSeq == 0 && sibling.cooldownRecordedSeq > 0 && sibling.quotaRecordedSeq == 0 {
		if sibling.nonQuotaCooldownUntil.After(now) || sibling.credentialRetryAfter.After(now) || effectiveAuthForceUntil(sibling).After(now) {
			sibling.nonQuotaCooldownRecordedSeq = sibling.cooldownRecordedSeq
		} else {
			promoteExpiredAuthCooldownWatermarks(sibling, now)
		}
	}
	if prevActive && !cooldown.NextRecoverAt.After(prevRecoverAt) && !hasUnwrappedActiveCredentialModelState(sibling, now) {
		changed := false
		if seq > sibling.cooldownRecordedSeq {
			sibling.cooldownRecordedSeq = seq
			changed = true
		}
		if seq > sibling.quotaRecordedSeq {
			sibling.quotaRecordedSeq = seq
			changed = true
		}
		for _, state := range sibling.ModelStates {
			if state != nil && state.Status != StatusDisabled {
				if seq > state.cooldownRecordedSeq {
					state.cooldownRecordedSeq = seq
					changed = true
				}
				if seq > state.credentialQuotaWrapSeq {
					state.credentialQuotaWrapSeq = seq
					changed = true
				}
			}
		}
		if !observedAt.IsZero() && observedAt.After(sibling.QuotaObservedAt) {
			sibling.QuotaObservedAt = observedAt
			changed = true
		}
		return changed
	}
	targetRecoverAt := cooldown.NextRecoverAt
	if prevAuthQuotaActive && prevRecoverAt.After(targetRecoverAt) {
		targetRecoverAt = prevRecoverAt
	}
	propagateCredentialQuotaToModelStatesLocked(sibling, nil, targetRecoverAt, cooldown.BackoffLevel, cooldown.cooldownSignals, prevActive, prevRecoverAt, now)
	for _, state := range sibling.ModelStates {
		if state != nil && state.Status != StatusDisabled {
			if seq > state.cooldownRecordedSeq {
				state.cooldownRecordedSeq = seq
			}
			if seq > state.credentialQuotaWrapSeq {
				state.credentialQuotaWrapSeq = seq
			}
		}
	}
	effectiveQuota := QuotaState{
		Exceeded:        true,
		Reason:          "credential_quota",
		NextRecoverAt:   targetRecoverAt,
		BackoffLevel:    cooldown.BackoffLevel,
		cooldownSignals: cooldown.cooldownSignals,
	}
	applyCooldownFields(&sibling.Quota, effectiveQuota)
	if sibling.nonQuotaCooldownUntil.After(now) && sibling.LastError != nil && !isQuotaCooldownResultError(sibling.LastError) {
		if isRefreshClearableCredentialError(sibling.LastError) {
			sibling.authCredentialRebindUntil = laterTime(sibling.authCredentialRebindUntil, sibling.nonQuotaCooldownUntil)
		} else if sibling.nonAuthCredentialLastError == nil {
			sibling.nonAuthCredentialLastError = cloneError(sibling.LastError)
		}
	}
	sanitizedErr, sanitizedMsg := sanitizeSharedQuotaError(effectiveQuota, lastErr, statusMessage)
	sibling.LastError = sanitizedErr
	sibling.StatusMessage = sanitizedMsg
	sibling.Status = StatusError
	if seq > sibling.cooldownRecordedSeq {
		sibling.cooldownRecordedSeq = seq
	}
	// A new quota window keeps only the source's provenance, even an unknown one.
	if !prevAuthQuotaActive {
		sibling.quotaRecordedSeq = 0
		sibling.QuotaObservedAt = time.Time{}
	}
	if seq > sibling.quotaRecordedSeq {
		sibling.quotaRecordedSeq = seq
	}
	if !observedAt.IsZero() {
		sibling.QuotaObservedAt = laterTime(sibling.QuotaObservedAt, observedAt)
	}
	updateAggregatedAvailability(sibling, now)
	return true
}

func preserveModelNonQuotaBeforeQuotaOverlay(state *ModelState, now time.Time) {
	if state == nil {
		return
	}
	hasActiveChallenge := state.Quota.Reason == "cloudflare challenge" && state.Quota.NextRecoverAt.After(now)
	hasIndependentNonQuota := state.nonQuotaCooldownUntil.After(now) ||
		(state.forceCooldownUntil.After(now) && !state.forceCooldownUntil.Equal(state.quotaForceCooldownUntil)) ||
		(state.NonQuota != nil && state.NonQuota.Challenge.NextRecoverAt.After(now)) ||
		hasActiveChallenge
	if hasIndependentNonQuota && state.nonQuotaCooldownRecordedSeq == 0 && state.cooldownRecordedSeq > 0 && state.quotaRecordedSeq == 0 {
		state.nonQuotaCooldownRecordedSeq = state.cooldownRecordedSeq
	} else if !hasIndependentNonQuota && state.quotaRecordedSeq == 0 && (state.cooldownRecordedSeq > 0 || state.nonQuotaCooldownRecordedSeq > 0) {
		promoteExpiredModelCooldownWatermarks(state, now)
	}
	if hasActiveChallenge {
		if state.Quota.NextRecoverAt.After(state.nonQuotaCooldownUntil) {
			state.nonQuotaCooldownUntil = state.Quota.NextRecoverAt
		}
		if state.Quota.NextRecoverAt.After(state.NextRetryAfter) {
			state.NextRetryAfter = state.Quota.NextRecoverAt
		}
	}
	needError := state.nonQuotaCooldownUntil.After(now) && state.LastError != nil && !isQuotaCooldownResultError(state.LastError) && (state.NonQuota == nil || state.NonQuota.Error == nil)
	needChallenge := hasActiveChallenge && (state.NonQuota == nil || !state.NonQuota.Challenge.NextRecoverAt.After(now))
	if needError || needChallenge {
		at := state.UpdatedAt
		if at.IsZero() {
			at = now
		}
		state.recordNonQuotaFailure(at, false, time.Time{})
	}
}

func restoreModelNonQuotaAfterQuotaRelease(state *ModelState, now time.Time) bool {
	if state == nil {
		return false
	}
	nonQuotaUntil := state.nonQuotaCooldownUntil
	forceUntil := state.forceCooldownUntil
	challengeActive := state.NonQuota != nil && state.NonQuota.Challenge.NextRecoverAt.After(now)
	if !nonQuotaUntil.After(now) && !forceUntil.After(now) && !challengeActive {
		return false
	}
	applyCooldownFields(&state.Quota, QuotaState{})
	retryUntil := laterTime(nonQuotaUntil, forceUntil)
	if challengeActive {
		applyCooldownFields(&state.Quota, state.NonQuota.Challenge)
		retryUntil = laterTime(retryUntil, state.NonQuota.Challenge.NextRecoverAt)
	}
	state.NextRetryAfter = retryUntil
	state.Unavailable = true
	state.Status = StatusError
	state.AccountEventAt = laterTime(state.AccountEventAt, now)
	state.cooldownRecordedSeq = state.nonQuotaCooldownRecordedSeq
	state.quotaRecordedSeq = 0
	if state.NonQuota != nil && (state.LastError == nil || isQuotaCooldownResultError(state.LastError)) {
		if state.NonQuota.Error != nil {
			state.LastError = cloneError(state.NonQuota.Error)
		}
		if reason := cooldownReason("", state.NonQuota.Challenge, state.NonQuota.Error); reason != "" {
			state.StatusMessage = reason
		}
	}
	return true
}

func preserveAuthOnlyRetryBeforeModelState(sibling *Auth, now time.Time) bool {
	if sibling == nil {
		return false
	}
	retryUntil := sibling.nonQuotaCooldownUntil
	if !retryUntil.After(now) && len(sibling.ModelStates) == 0 && sibling.Unavailable && sibling.NextRetryAfter.After(now) &&
		!(sibling.Quota.Exceeded && (sibling.Quota.Reason == "credential_quota" || sibling.Quota.Reason == "quota")) {
		retryUntil = sibling.NextRetryAfter
	}
	if !retryUntil.After(now) || !retryUntil.After(sibling.credentialRetryAfter) {
		return false
	}
	if authForce := effectiveAuthForceUntil(sibling); authForce.After(now) && !retryUntil.After(authForce) {
		return false
	}
	sibling.credentialRetryAfter = retryUntil
	priorErr := sibling.LastError
	if priorErr == nil || isQuotaCooldownResultError(priorErr) {
		priorErr = sibling.nonAuthCredentialLastError
	}
	if priorErr != nil && !isQuotaCooldownResultError(priorErr) {
		if isRefreshClearableCredentialError(priorErr) {
			if retryUntil.After(sibling.authCredentialRebindUntil) {
				sibling.authCredentialRebindUntil = retryUntil
			}
		} else {
			if retryUntil.After(sibling.nonAuthCredentialRetryAfter) {
				sibling.nonAuthCredentialRetryAfter = retryUntil
				sibling.nonAuthCredentialLastError = cloneError(priorErr)
			} else if sibling.nonAuthCredentialLastError == nil {
				sibling.nonAuthCredentialLastError = cloneError(priorErr)
			}
			if shouldRebindSessionAffinityOnError(priorErr) && retryUntil.After(sibling.nonAuthCredentialRebindUntil) {
				sibling.nonAuthCredentialRebindUntil = retryUntil
			}
		}
	} else if !sibling.authCredentialRebindUntil.After(now) {
		if retryUntil.After(sibling.nonAuthCredentialRetryAfter) {
			sibling.nonAuthCredentialRetryAfter = retryUntil
		}
	}
	return true
}

// promoteLegacyAuthQuotaBeforeModelState normalizes a live legacy auth-only "quota" cooldown recorded with no ModelStates into the credential_quota layer before creating the credential's first ModelState, so the existing credential-wide block is not downgraded to an ignored model aggregate once ModelStates becomes non-empty.
func promoteLegacyAuthQuotaBeforeModelState(sibling *Auth, now time.Time) bool {
	if sibling == nil || len(sibling.ModelStates) > 0 {
		return false
	}
	if !sibling.Quota.Exceeded || sibling.Quota.Reason != "quota" || !sibling.Quota.NextRecoverAt.After(now) {
		return false
	}
	sibling.Quota.Reason = "credential_quota"
	if sibling.quotaForceCooldownUntil.After(now) && sibling.quotaForceCooldownUntil.After(sibling.credQuotaForceUntil) {
		sibling.credQuotaForceUntil = sibling.quotaForceCooldownUntil
	}
	sibling.Unavailable = true
	if sibling.Status == "" || sibling.Status == StatusActive {
		sibling.Status = StatusError
	}
	if sibling.NextRetryAfter.Before(sibling.Quota.NextRecoverAt) {
		sibling.NextRetryAfter = sibling.Quota.NextRecoverAt
	}
	return true
}

// applySiblingModelQuota cools modelKey on sibling until cooldown.NextRecoverAt and reports whether anything changed. The caller holds the manager lock.
func applySiblingModelQuota(sibling *Auth, modelKey string, cooldown QuotaState, lastErr *Error, statusMessage string, seq uint64, observedAt, now time.Time) bool {
	if accountGroupQuotaValuesFencedByValues(seq, observedAt, sibling.fullQuotaResetSeq, sibling.FullQuotaResetAt) {
		return false
	}
	existing := existingModelState(sibling, modelKey)
	if existing != nil && seq > 0 &&
		((existing.quotaResetSeq > 0 && seq <= existing.quotaResetSeq) ||
			(existing.credentialQuotaShadow != nil && existing.credentialQuotaShadow.quotaResetSeq > 0 && seq <= existing.credentialQuotaShadow.quotaResetSeq)) {
		return false
	}
	if !observedAt.IsZero() && existing != nil {
		modelResetAt := laterTime(existing.QuotaResetAt, existing.QuotaResetFenceAt)
		if shadow := existing.credentialQuotaShadow; shadow != nil {
			modelResetAt = laterTime(modelResetAt, laterTime(shadow.QuotaResetAt, shadow.QuotaResetFenceAt))
		}
		if !modelResetAt.IsZero() && !observedAt.After(modelResetAt) {
			return false
		}
	}
	preserveAuthOnlyRetryBeforeModelState(sibling, now)
	promoteLegacyAuthQuotaBeforeModelState(sibling, now)
	state := ensureModelState(sibling, modelKey)
	if state.Status == StatusDisabled {
		return false
	}
	// Preserve an active outer credential quota wrapper by copying the independent model deadline into credentialQuotaShadow so it outlives the credential window.
	credQuotaActive := sibling.Quota.Reason == "credential_quota" && sibling.Quota.NextRecoverAt.After(now)
	credForceUntil := effectiveCredQuotaForceUntil(sibling)
	credForceActive := credForceUntil.After(now)
	credActive := credQuotaActive || credForceActive
	if (state.credentialQuotaPropagated || state.Quota.Reason == "credential_quota") && !credActive {
		releaseModelWrap(state, now)
	}
	if credActive {
		shadow := state.credentialQuotaShadow
		if shadow == nil {
			shadow = &ModelState{}
		}
		if shadow.Quota.Exceeded && shadow.Quota.Reason == "quota" && !cooldown.NextRecoverAt.After(shadow.Quota.NextRecoverAt) {
			changed := false
			if seq > shadow.cooldownRecordedSeq {
				shadow.cooldownRecordedSeq = seq
				changed = true
			}
			if seq > shadow.quotaRecordedSeq {
				shadow.quotaRecordedSeq = seq
				changed = true
			}
			if seq > state.cooldownRecordedSeq {
				state.cooldownRecordedSeq = seq
				changed = true
			}
			if !observedAt.IsZero() && observedAt.After(shadow.QuotaObservedAt) {
				shadow.QuotaObservedAt = observedAt
				changed = true
			}
			return changed
		}
		shadowQuotaActive := shadow.Quota.Exceeded && shadow.Quota.Reason == "quota" && shadow.Quota.NextRecoverAt.After(now)
		shadow.Unavailable = true
		shadow.Status = StatusError
		preserveModelNonQuotaBeforeQuotaOverlay(shadow, now)
		shadow.AccountEventAt = laterTime(shadow.AccountEventAt, now)
		effectiveQuota := QuotaState{
			Exceeded:        true,
			Reason:          "quota",
			NextRecoverAt:   cooldown.NextRecoverAt,
			BackoffLevel:    cooldown.BackoffLevel,
			cooldownSignals: cooldown.cooldownSignals,
		}
		sanitizedErr, sanitizedMsg := sanitizeSharedQuotaError(effectiveQuota, lastErr, statusMessage)
		shadow.LastError = sanitizedErr
		shadow.StatusMessage = sanitizedMsg
		if shadow.NextRetryAfter.Before(cooldown.NextRecoverAt) {
			shadow.NextRetryAfter = cooldown.NextRecoverAt
		}
		applyCooldownFields(&shadow.Quota, effectiveQuota)
		if seq > shadow.cooldownRecordedSeq {
			shadow.cooldownRecordedSeq = seq
		}
		// A new quota window keeps only the source's provenance, even an unknown one. Readers combine the shadow's watermarks with the wrapper's, so both are cleared.
		if !shadowQuotaActive {
			shadow.quotaRecordedSeq = 0
			shadow.QuotaObservedAt = time.Time{}
			state.quotaRecordedSeq = 0
			state.QuotaObservedAt = time.Time{}
		}
		if seq > shadow.quotaRecordedSeq {
			shadow.quotaRecordedSeq = seq
		}
		if !observedAt.IsZero() {
			shadow.QuotaObservedAt = laterTime(shadow.QuotaObservedAt, observedAt)
		}
		state.credentialQuotaShadow = shadow
		state.credentialQuotaPropagated = true
		state.Unavailable = true
		state.Status = StatusError
		state.AccountEventAt = laterTime(state.AccountEventAt, now)
		if cooldown.NextRecoverAt.After(state.NextRetryAfter) {
			state.NextRetryAfter = cooldown.NextRecoverAt
		}
		if credQuotaActive && sibling.Quota.NextRecoverAt.After(state.NextRetryAfter) {
			state.NextRetryAfter = sibling.Quota.NextRecoverAt
		}
		if credForceActive && credForceUntil.After(state.NextRetryAfter) {
			state.NextRetryAfter = credForceUntil
		}
		if credQuotaActive && !(state.Quota.Exceeded && state.Quota.Reason == "credential_quota") {
			applyCooldownFields(&state.Quota, QuotaState{
				Exceeded:        true,
				Reason:          "credential_quota",
				NextRecoverAt:   sibling.Quota.NextRecoverAt,
				BackoffLevel:    sibling.Quota.BackoffLevel,
				cooldownSignals: sibling.Quota.cooldownSignals,
			})
		}
		if seq > state.cooldownRecordedSeq {
			state.cooldownRecordedSeq = seq
		}
		updateAggregatedAvailability(sibling, now)
		return true
	}
	if state.Quota.Exceeded && state.Quota.Reason == "quota" && !cooldown.NextRecoverAt.After(state.Quota.NextRecoverAt) {
		changed := false
		if seq > state.cooldownRecordedSeq {
			state.cooldownRecordedSeq = seq
			changed = true
		}
		if seq > state.quotaRecordedSeq {
			state.quotaRecordedSeq = seq
			changed = true
		}
		if !observedAt.IsZero() && observedAt.After(state.QuotaObservedAt) {
			state.QuotaObservedAt = observedAt
			changed = true
		}
		return changed
	}
	stateQuotaActive := state.Quota.Exceeded && state.Quota.Reason == "quota" && state.Quota.NextRecoverAt.After(now)
	state.Unavailable = true
	state.Status = StatusError
	preserveModelNonQuotaBeforeQuotaOverlay(state, now)
	state.AccountEventAt = laterTime(state.AccountEventAt, now)
	effectiveQuota := QuotaState{
		Exceeded:        true,
		Reason:          "quota",
		NextRecoverAt:   cooldown.NextRecoverAt,
		BackoffLevel:    cooldown.BackoffLevel,
		cooldownSignals: cooldown.cooldownSignals,
	}
	sanitizedErr, sanitizedMsg := sanitizeSharedQuotaError(effectiveQuota, lastErr, statusMessage)
	state.LastError = sanitizedErr
	state.StatusMessage = sanitizedMsg
	if state.NextRetryAfter.Before(cooldown.NextRecoverAt) {
		state.NextRetryAfter = cooldown.NextRecoverAt
	}
	applyCooldownFields(&state.Quota, effectiveQuota)
	if seq > state.cooldownRecordedSeq {
		state.cooldownRecordedSeq = seq
	}
	// A new quota window keeps only the source's provenance, even an unknown one.
	if !stateQuotaActive {
		state.quotaRecordedSeq = 0
		state.QuotaObservedAt = time.Time{}
	}
	if seq > state.quotaRecordedSeq {
		state.quotaRecordedSeq = seq
	}
	if !observedAt.IsZero() {
		state.QuotaObservedAt = laterTime(state.QuotaObservedAt, observedAt)
	}
	updateAggregatedAvailability(sibling, now)
	return true
}

// accountGroupLookupKey carries a func(authID string) string that returns the account group of
// any registered auth. The manager supplies it to selectors because an unavailable bound login
// is absent from the candidates a selector receives.
type accountGroupLookupKey struct{}

// withAccountGroupLookup lets a selector resolve the account group of any registered or recently removed auth. The lookup takes the manager read lock, so the selector must be called without it held.
func (m *Manager) withAccountGroupLookup(ctx context.Context) context.Context {
	return context.WithValue(ctx, accountGroupLookupKey{}, func(authID string) string {
		m.mu.RLock()
		defer m.mu.RUnlock()
		if auth := m.auths[authID]; auth != nil {
			return accountGroupKey(auth)
		}
		return m.removedAuthGroups[authID]
	})
}

func (s *SessionAffinitySelector) rememberAccountGroup(auth *Auth) {
	if s == nil || auth == nil || auth.ID == "" {
		return
	}
	group := accountGroupKey(auth)
	s.authGroupsMu.RLock()
	existing, ok := s.authGroups[auth.ID]
	s.authGroupsMu.RUnlock()
	if group == "" {
		if !ok {
			return
		}
		s.authGroupsMu.Lock()
		delete(s.authGroups, auth.ID)
		s.authGroupsMu.Unlock()
		return
	}
	if ok && existing == group {
		return
	}
	s.authGroupsMu.Lock()
	if s.authGroups == nil {
		s.authGroups = make(map[string]string)
	}
	s.authGroups[auth.ID] = group
	s.authGroupsMu.Unlock()
}

func (s *SessionAffinitySelector) accountGroupForAuth(authID string) string {
	if s == nil || authID == "" {
		return ""
	}
	s.authGroupsMu.RLock()
	defer s.authGroupsMu.RUnlock()
	return s.authGroups[authID]
}

func authSliceContainsID(auths []*Auth, id string) bool {
	if id == "" {
		return false
	}
	for _, auth := range auths {
		if auth != nil && auth.ID == id {
			return true
		}
	}
	return false
}

// firstAvailableAccountSibling returns the first login, in login order, of boundAuthID's account group that is in available, or nil when boundAuthID has no group, is itself still available, or has no available sibling. The group is read from candidates, or from the manager's lookup in ctx when the bound login is not among them (falling back to the selector's recorded group history for standalone callers without a manager); available holds the eligible logins across priority tiers.
func (s *SessionAffinitySelector) firstAvailableAccountSibling(ctx context.Context, candidates, available []*Auth, boundAuthID string) *Auth {
	if boundAuthID == "" || authSliceContainsID(available, boundAuthID) {
		return nil
	}
	group := ""
	foundInCandidates := false
	for _, candidate := range candidates {
		if candidate != nil && candidate.ID == boundAuthID {
			group = accountGroupKey(candidate)
			foundInCandidates = true
			break
		}
	}
	if !foundInCandidates {
		if lookup, ok := ctx.Value(accountGroupLookupKey{}).(func(string) string); ok {
			group = lookup(boundAuthID)
		} else {
			group = s.accountGroupForAuth(boundAuthID)
		}
	}
	if group == "" {
		return nil
	}
	var sibling *Auth
	for _, candidate := range available {
		if candidate == nil || candidate.ID == boundAuthID || accountGroupKey(candidate) != group {
			continue
		}
		if sibling == nil || accountLoginBefore(candidate, sibling) {
			sibling = candidate
		}
	}
	return sibling
}

// pickFailover chooses where a session goes when its bound login, boundAuthID, is unavailable: another login of the same account when one is available, because it serves the same account the session was using, otherwise the fallback selector over fallbackAuths.
func (s *SessionAffinitySelector) pickFailover(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, candidates, available, fallbackAuths []*Auth, boundAuthID string, reservation **weightedReservation) (*Auth, error) {
	if sibling := s.firstAvailableAccountSibling(ctx, candidates, available, boundAuthID); sibling != nil {
		return s.pickWithAffinityReservation(ctx, provider, model, opts, available, sibling, reservation)
	}
	return s.pickWithAffinityReservation(ctx, provider, model, opts, fallbackAuths, nil, reservation)
}

// pickFailoverBinding chooses where a session goes when its bound login, boundAuthID, cannot serve it: another login of the same account wins when one is available, otherwise it delegates to pickBindingCandidate (preserving the binding through a transient outage or consulting session binding advisors).
func (s *SessionAffinitySelector) pickFailoverBinding(
	ctx context.Context,
	provider string,
	model string,
	opts cliproxyexecutor.Options,
	candidates []*Auth,
	available []*Auth,
	fallbackAuths []*Auth,
	boundAuthID string,
	reservation **weightedReservation,
	preserveBinding bool,
) (*Auth, SessionBindingAdvice, error) {
	if sibling := s.firstAvailableAccountSibling(ctx, candidates, available, boundAuthID); sibling != nil {
		picked, errPick := s.pickWithAffinityReservation(ctx, provider, model, opts, available, sibling, reservation)
		return picked, SessionBindingAdvice{}, errPick
	}
	return s.pickBindingCandidate(ctx, provider, model, opts, available, fallbackAuths, reservation, preserveBinding)
}

// hasScheduledAccountGroup reports whether two entries share an account group.
func hasScheduledAccountGroup(entries []*scheduledAuth) bool {
	var seen map[string]struct{}
	for _, entry := range entries {
		if entry == nil || entry.meta == nil || entry.meta.accountGroup == "" {
			continue
		}
		if _, ok := seen[entry.meta.accountGroup]; ok {
			return true
		}
		if seen == nil {
			seen = make(map[string]struct{})
		}
		seen[entry.meta.accountGroup] = struct{}{}
	}
	return false
}

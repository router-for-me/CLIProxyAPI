package auth

import (
	"net/http"
	"strings"
	"time"
)

// clearNonQuotaCooldownsForReset clears remaining non-quota timed cooldowns
// (such as transient 5xx, 403/404, Cloudflare challenge, or status-0 error
// cooldowns) after ResetCredentialQuota has released quota layers.
// Terminal unauthorized, rejected active access token, sign-in-required
// (without a valid access token), and disabled states are preserved.
func clearNonQuotaCooldownsForReset(auth *Auth, now time.Time, resetSeq uint64) {
	if auth == nil {
		return
	}
	if hasUnauthorizedAuthFailure(auth) || hasRejectedActiveAccessToken(auth) || (auth.RequiresSignIn && !auth.HasValidAccessToken(now)) {
		return
	}

	clearedAnyModel := false
	for _, state := range auth.ModelStates {
		if state == nil || !modelStateHasTimedCooldown(state) {
			continue
		}
		if state.Status == StatusDisabled {
			clearModelStateTimedCooldownFields(state)
		} else {
			resetModelState(state, state.UpdatedAt)
		}
		if resetSeq > 0 && resetSeq > state.cooldownExpiredSeq {
			state.cooldownExpiredSeq = resetSeq
		}
		clearedAnyModel = true
	}

	if !clearedAnyModel && !authHasTimedCooldown(auth) {
		return
	}

	clearAuthTimedCooldownFields(auth)
	if resetSeq > 0 && resetSeq > auth.cooldownExpiredSeq {
		auth.cooldownExpiredSeq = resetSeq
	}

	if auth.Disabled || auth.Status == StatusDisabled {
		return
	}

	auth.Unavailable = false
	if len(auth.ModelStates) > 0 {
		updateAggregatedAvailability(auth, now)
	}
	if !hasModelError(auth, now) {
		if !hasSignInRequiredNotice(auth) {
			auth.LastError = nil
			auth.StatusMessage = ""
			auth.Status = StatusActive
		}
		return
	}

	var latest *ModelState
	for _, state := range auth.ModelStates {
		if state != nil && state.LastError != nil && (latest == nil || state.UpdatedAt.After(latest.UpdatedAt)) {
			latest = state
		}
	}
	if latest != nil {
		auth.LastError, auth.StatusMessage, auth.Status = cloneError(latest.LastError), latest.StatusMessage, StatusError
	} else if !auth.Unavailable && !hasSignInRequiredNotice(auth) {
		auth.LastError, auth.StatusMessage, auth.Status = nil, "", StatusActive
	}
}

func hasSignInRequiredNotice(auth *Auth) bool {
	if auth == nil || !auth.RequiresSignIn {
		return false
	}
	if auth.LastError != nil && (auth.LastError.StatusCode() == http.StatusUnauthorized ||
		strings.EqualFold(auth.LastError.Code, "unauthorized") ||
		isInvalidGrantResultError(auth.LastError)) {
		return true
	}
	return strings.Contains(strings.ToLower(auth.StatusMessage), "unauthorized") ||
		isInvalidGrantErrorMessage(auth.StatusMessage)
}

func modelStateHasTimedCooldown(state *ModelState) bool {
	if state == nil {
		return false
	}
	return !state.NextRetryAfter.IsZero() ||
		state.Quota.Exceeded ||
		!state.Quota.NextRecoverAt.IsZero() ||
		!state.forceCooldownUntil.IsZero() ||
		!state.quotaForceCooldownUntil.IsZero() ||
		!state.nonQuotaCooldownUntil.IsZero() ||
		!state.nonCapacityCooldownUntil.IsZero() ||
		!state.nonAuthNonQuotaCooldownUntil.IsZero() ||
		!state.nonAuthNonCapacityCooldownUntil.IsZero() ||
		state.NonQuota != nil ||
		state.credentialQuotaShadow != nil ||
		state.credentialQuotaPropagated
}

func clearModelStateTimedCooldownFields(state *ModelState) {
	if state == nil {
		return
	}
	state.NextRetryAfter = time.Time{}
	applyCooldownFields(&state.Quota, QuotaState{})
	state.cooldownRecordedSeq = 0
	state.forceCooldownUntil = time.Time{}
	state.quotaForceCooldownUntil = time.Time{}
	state.AccountEventAt = time.Time{}
	state.NonQuota = nil
	state.nonQuotaCooldownUntil = time.Time{}
	state.nonCapacityCooldownUntil = time.Time{}
	state.nonAuthNonQuotaCooldownUntil = time.Time{}
	state.nonAuthNonCapacityCooldownUntil = time.Time{}
	state.credentialQuotaShadow = nil
	state.credentialQuotaPropagated = false
}

func authHasTimedCooldown(auth *Auth) bool {
	if auth == nil {
		return false
	}
	return !auth.NextRetryAfter.IsZero() ||
		auth.Quota.Exceeded ||
		!auth.Quota.NextRecoverAt.IsZero() ||
		!auth.forceCooldownUntil.IsZero() ||
		!auth.quotaForceCooldownUntil.IsZero() ||
		!auth.credQuotaForceUntil.IsZero() ||
		!auth.credentialRetryAfter.IsZero() ||
		!auth.authCredentialRebindUntil.IsZero() ||
		!auth.nonAuthCredentialRetryAfter.IsZero() ||
		auth.nonAuthCredentialLastError != nil ||
		!auth.nonAuthCredentialRebindUntil.IsZero() ||
		!auth.nonQuotaCooldownUntil.IsZero()
}

func clearAuthTimedCooldownFields(auth *Auth) {
	if auth == nil {
		return
	}
	auth.NextRetryAfter = time.Time{}
	applyCooldownFields(&auth.Quota, QuotaState{})
	auth.cooldownRecordedSeq = 0
	auth.forceCooldownUntil = time.Time{}
	auth.quotaForceCooldownUntil = time.Time{}
	auth.credQuotaForceUntil = time.Time{}
	auth.credentialRetryAfter = time.Time{}
	auth.authCredentialRebindUntil = time.Time{}
	auth.nonAuthCredentialRetryAfter = time.Time{}
	auth.nonAuthCredentialLastError = nil
	auth.nonAuthCredentialRebindUntil = time.Time{}
	auth.nonQuotaCooldownUntil = time.Time{}
}
